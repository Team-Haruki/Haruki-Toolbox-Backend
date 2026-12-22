package oauth2

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	_ "github.com/lib/pq"
)

func TestPurgeHydraRefreshGrantsScopesToClientAndNetwork(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const network = "00000000-0000-0000-0000-000000000001"
	mock.ExpectQuery("SELECT .*nid FROM hydra_client WHERE id").WithArgs("fixture-client").WillReturnRows(sqlmock.NewRows([]string{"nid"}).AddRow(network))
	mock.ExpectExec("DELETE FROM hydra_oauth2_refresh WHERE client_id = .* AND nid =").WithArgs("fixture-client", network).WillReturnResult(sqlmock.NewResult(0, 2))
	if err := NewHydraRefreshGrantPurger(db)(t.Context(), "fixture-client"); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestHydraGrantLocksReleaseAfterSuccessOrFailure(t *testing.T) {
	fixtureErr := errors.New("fixture lock unavailable")
	for _, tc := range []struct {
		name            string
		exclusive, fail bool
	}{
		{"shared", false, false},
		{"exclusive", true, false},
		{"lock failure", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			mock.ExpectExec("^BEGIN$").WillReturnResult(sqlmock.NewResult(0, 0))
			query := "SELECT pg_advisory_xact_lock"
			if !tc.exclusive {
				query += "_shared"
			}
			exec := mock.ExpectExec(query).WithArgs("client")
			if tc.fail {
				exec.WillReturnError(fixtureErr)
				mock.ExpectClose()
			} else {
				exec.WillReturnResult(sqlmock.NewResult(0, 1))
				mock.ExpectExec("^ROLLBACK$").WillReturnResult(sqlmock.NewResult(0, 0))
			}
			release, err := NewHydraClientGrantLocker(db)(t.Context(), "client", tc.exclusive)
			if tc.fail {
				if !errors.Is(err, fixtureErr) {
					t.Fatalf("lock returned %v", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				release()
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRefreshGrantPurgeRefusesUnknownNetwork(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := NewHydraRefreshGrantPurger(db)(t.Context(), " "); err == nil {
		t.Fatal("empty client ID was accepted")
	}
	mock.ExpectQuery("SELECT .*nid FROM hydra_client").WithArgs("unknown").
		WillReturnRows(sqlmock.NewRows([]string{"nid"}).AddRow(nil))
	if err := NewHydraRefreshGrantPurger(db)(t.Context(), "unknown"); err == nil {
		t.Fatal("purge was performed without a network")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Hydra revokes by subject and client over every flow with a consent. A limit or an
// expiry condition here would leave out subjects whose grants are still valid.
func TestGrantSubjectsMatchWhatHydraRevokes(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const network = "00000000-0000-0000-0000-000000000001"
	expect := func() *sqlmock.ExpectedQuery {
		mock.ExpectQuery("SELECT .*nid FROM hydra_client WHERE id").WithArgs("fixture-client").WillReturnRows(sqlmock.NewRows([]string{"nid"}).AddRow(network))
		return mock.ExpectQuery(`^SELECT DISTINCT subject FROM hydra_oauth2_flow WHERE client_id = \$1 `+
			`AND nid = \$2::uuid AND consent_challenge_id IS NOT NULL AND subject <> '' ORDER BY subject$`).
			WithArgs("fixture-client", network)
	}
	list := NewHydraGrantSubjectLister(db)

	expect().WillReturnRows(sqlmock.NewRows([]string{"subject"}).AddRow("first").AddRow("second"))
	if subjects, err := list(t.Context(), "fixture-client"); err != nil || !slices.Equal(subjects, []string{"first", "second"}) {
		t.Fatalf("subjects = %v, %v", subjects, err)
	}
	expect().WillReturnRows(sqlmock.NewRows([]string{"subject"}))
	if subjects, err := list(t.Context(), "fixture-client"); err != nil || len(subjects) != 0 {
		t.Fatalf("subjects of an unused client = %v, %v", subjects, err)
	}
	// A list that broke off is not a list.
	fixtureErr := errors.New("fixture connection lost")
	expect().WillReturnRows(sqlmock.NewRows([]string{"subject"}).AddRow("first").AddRow("second").RowError(1, fixtureErr))
	if subjects, err := list(t.Context(), "fixture-client"); !errors.Is(err, fixtureErr) || subjects != nil {
		t.Fatalf("interrupted list = %v, %v", subjects, err)
	}
	expect().WillReturnError(fixtureErr)
	if _, err := list(t.Context(), "fixture-client"); !errors.Is(err, fixtureErr) {
		t.Fatalf("refused list returned %v", err)
	}
	// "Nobody holds a grant" would be wrong for a client this store does not know.
	mock.ExpectQuery("SELECT .*nid FROM hydra_client").WithArgs("unknown").
		WillReturnRows(sqlmock.NewRows([]string{"nid"}).AddRow(nil))
	if subjects, err := list(t.Context(), "unknown"); err == nil {
		t.Fatalf("subjects of an unknown client = %v, want an error", subjects)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// silentPostgres accepts sessions and then never answers, like a stalled host.
func silentPostgres(t *testing.T) *sql.DB {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	t.Cleanup(func() {
		close(stop)
		_ = listener.Close()
	})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				<-stop
				_ = conn.Close()
			}()
			go func() {
				var size [4]byte
				if _, err := io.ReadFull(conn, size[:]); err != nil {
					return
				}
				startup := make([]byte, binary.BigEndian.Uint32(size[:])-4)
				if _, err := io.ReadFull(conn, startup); err != nil {
					return
				}
				if binary.BigEndian.Uint32(startup) == 3<<16 { // a session, not a cancel request
					_, _ = conn.Write([]byte("R\x00\x00\x00\x08\x00\x00\x00\x00" + // authentication ok
						"K\x00\x00\x00\x0c\x00\x00\x00\x01\x00\x00\x00\x02" + // cancel key
						"Z\x00\x00\x00\x05I")) // ready
				}
				_, _ = io.Copy(io.Discard, conn)
			}()
		}
	}()
	db, err := sql.Open("postgres", "postgres://fixture:fixture@"+listener.Addr().String()+"/fixture?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// lib/pq keeps waiting for a silent server after the context has ended. The caller
// holds the client's exclusive lock and must get its answer in time all the same.
func TestGrantStoreCallsEndWithTheirContext(t *testing.T) {
	db := silentPostgres(t)
	cfg := NewHydraConfig(HydraConfigOptions{
		PurgeRefreshGrants: NewHydraRefreshGrantPurger(db),
		GrantSubjects:      NewHydraGrantSubjectLister(db),
		ConsentSubjects: func(ctx context.Context, clientID string, _ int) ([]string, error) {
			return NewHydraGrantSubjectLister(db)(ctx, clientID)
		},
	})
	for name, call := range map[string]func(context.Context) error{
		"purge": func(ctx context.Context) error { return cfg.PurgeRefreshGrants(ctx, "fixture-client") },
		"list": func(ctx context.Context) error {
			_, err := cfg.ListGrantSubjects(ctx, "fixture-client")
			return err
		},
		"consent index": func(ctx context.Context) error {
			_, err := cfg.ListConsentSubjects(ctx, "fixture-client", 3)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- call(ctx) }()
			select {
			case err := <-done:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("a silent store returned %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("still waiting for a silent store long after the deadline")
			}
		})
	}
}

func TestGrantStoreCallsReportAPanic(t *testing.T) {
	cfg := NewHydraConfig(HydraConfigOptions{PurgeRefreshGrants: func(context.Context, string) error { panic("fixture") }})
	if err := cfg.PurgeRefreshGrants(t.Context(), "fixture-client"); err == nil {
		t.Fatal("a purge that panicked was reported as done")
	}
}
