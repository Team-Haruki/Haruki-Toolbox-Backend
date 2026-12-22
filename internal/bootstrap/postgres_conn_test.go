package bootstrap

import (
	"bufio"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/pgadvisory"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"

	"github.com/gofiber/fiber/v3"
)

// stallingPostgres speaks enough of the PostgreSQL protocol for a connection and
// for statements without arguments. It never answers a statement with arguments,
// nor one that contains "stall", and it ignores cancel requests, like a server
// whose process is frozen.
type stallingPostgres struct {
	url string

	mu       sync.Mutex
	sessions []map[string]string
	// silent makes it accept connections and say nothing at all.
	silent bool
}

func newStallingPostgres(t *testing.T) *stallingPostgres {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &stallingPostgres{url: "postgres://fixture:fixture@" + listener.Addr().String() + "/fixture?sslmode=disable"}
	var connections sync.WaitGroup
	t.Cleanup(func() { _ = listener.Close(); connections.Wait() })
	connections.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			context.AfterFunc(t.Context(), func() { _ = conn.Close() })
			connections.Go(func() { defer conn.Close(); server.serve(conn) })
		}
	})
	return server
}

func (s *stallingPostgres) serve(conn net.Conn) {
	in := bufio.NewReader(conn)
	message := func() []byte {
		var size [4]byte
		if _, err := io.ReadFull(in, size[:]); err != nil {
			return nil
		}
		body := make([]byte, binary.BigEndian.Uint32(size[:])-4)
		if _, err := io.ReadFull(in, body); err != nil {
			return nil
		}
		return body
	}
	answer := func(kind byte, body string) {
		out := binary.BigEndian.AppendUint32([]byte{kind}, uint32(len(body)+4))
		_, _ = conn.Write(append(out, body...))
	}

	startup := message()
	if len(startup) < 4 || binary.BigEndian.Uint32(startup) != 3<<16 || s.silent {
		_, _ = io.Copy(io.Discard, in)
		return
	}
	settings := make(map[string]string)
	fields := strings.Split(string(startup[4:]), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		settings[fields[i]] = fields[i+1]
	}
	s.mu.Lock()
	s.sessions = append(s.sessions, settings)
	s.mu.Unlock()

	answer('R', "\x00\x00\x00\x00")
	answer('K', "\x00\x00\x00\x01\x00\x00\x00\x02")
	answer('Z', "I")
	for {
		kind, err := in.ReadByte()
		if err != nil {
			return
		}
		body := string(message())
		statement := strings.TrimSuffix(body, "\x00")
		if kind != 'Q' || strings.Contains(statement, "stall") {
			_, _ = io.Copy(io.Discard, in)
			return
		}
		switch command, _, _ := strings.Cut(statement, " "); command {
		case "SELECT":
			answer('T', "\x00\x01n\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x17\x00\x04\xff\xff\xff\xff\x00\x00")
			answer('D', "\x00\x01\x00\x00\x00\x011")
			if strings.Contains(statement, "more") {
				_, _ = io.Copy(io.Discard, in)
				return
			}
			answer('C', "SELECT 1\x00")
			answer('Z', "I")
		case "BEGIN":
			answer('C', "BEGIN\x00")
			answer('Z', "T")
		case "ROLLBACK":
			answer('C', "ROLLBACK\x00")
			answer('Z', "I")
		case "COMMIT":
			_, _ = io.Copy(io.Discard, in)
			return
		}
	}
}

func TestToolboxSessionsHaveServerSideLimits(t *testing.T) {
	if toolboxLockTimeout < startupDependencyTimeout || toolboxStatementTimeout < startupDependencyTimeout {
		t.Error("a step of the start-up migration may wait longer than the server lets it")
	}
	if toolboxStatementTimeout < api.AdminRequestTimeout {
		t.Error("the server ends statements before the deadline of an administrator request")
	}
	for name, tc := range map[string]struct {
		open            func(string, string, int, int) (*sql.DB, error)
		query           string
		statement, lock string
	}{
		"toolbox":              {open: openToolboxSQLDB, statement: "60000", lock: "15000"},
		"values from the URL":  {open: openToolboxSQLDB, query: "&statement_timeout=5000&lock_timeout=0", statement: "5000", lock: "0"},
		"options from the URL": {open: openToolboxSQLDB, query: "&options=-c%20statement_timeout%3D5000", lock: "15000"},
		"other databases":      {open: openTunedSQLDB},
	} {
		t.Run(name, func(t *testing.T) {
			server := newStallingPostgres(t)
			db, err := tc.open("postgres", server.url+tc.query, 1, 1)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.ExecContext(t.Context(), "SELECT"); err != nil {
				t.Fatal(err)
			}
			got := server.sessions[0]
			if got["statement_timeout"] != tc.statement || got["lock_timeout"] != tc.lock {
				t.Errorf("statement_timeout %q, lock_timeout %q", got["statement_timeout"], got["lock_timeout"])
			}
			if value, set := got["idle_in_transaction_session_timeout"]; set {
				t.Errorf("idle_in_transaction_session_timeout = %q ends the advisory lock of a transfer", value)
			}
		})
	}
}

// A transaction gives its connection back a moment after its context has ended.
func expectNoConnections(t *testing.T, db *sql.DB) {
	t.Helper()
	for deadline := time.Now().Add(postgresCancelGrace + 2*time.Second); db.Stats().OpenConnections != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the pool keeps %d stalled connections", db.Stats().OpenConnections)
		}
	}
}

// Each of these waits for an answer that never comes. It must end soon after its
// context, and the connection must not go back to the pool.
func TestStalledPostgreSQLReleasesItsCallers(t *testing.T) {
	const limit = 100 * time.Millisecond
	begin := func(ctx context.Context, db *sql.DB) (*sql.Tx, error) { return db.BeginTx(ctx, nil) }
	for name, wait := range map[string]func(context.Context, *sql.DB) error{
		"query": func(ctx context.Context, db *sql.DB) error {
			rows, err := db.QueryContext(ctx, "SELECT $1", 1)
			if err == nil {
				_ = rows.Close()
			}
			return err
		},
		"exec": func(ctx context.Context, db *sql.DB) error {
			_, err := db.ExecContext(ctx, "stall")
			return err
		},
		"rows": func(ctx context.Context, db *sql.DB) error {
			rows, err := db.QueryContext(ctx, "SELECT more")
			if err != nil {
				return err
			}
			for rows.Next() {
			}
			return rows.Err()
		},
		"ping": func(ctx context.Context, db *sql.DB) error { return db.PingContext(ctx) },
		"prepare": func(ctx context.Context, db *sql.DB) error {
			statement, err := db.PrepareContext(ctx, "SELECT $1")
			if err == nil {
				_ = statement.Close()
			}
			return err
		},
		"in a transaction": func(ctx context.Context, db *sql.DB) error {
			tx, err := begin(ctx, db)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			_, err = tx.ExecContext(ctx, "stall")
			return err
		},
		"commit": func(ctx context.Context, db *sql.DB) error {
			tx, err := begin(ctx, db)
			if err != nil {
				return err
			}
			return tx.Commit()
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := newStallingPostgres(t)
			db, err := openToolboxSQLDB("postgres", server.url, 1, 1)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			// The connection is open already, so that only the limit of the operation
			// itself can end the wait.
			if _, err := db.ExecContext(t.Context(), "SELECT"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), limit)
			defer cancel()
			started := time.Now()
			err = wait(ctx, db)
			if elapsed := time.Since(started); err == nil || elapsed > limit+postgresCancelGrace+2*time.Second {
				t.Fatalf("ended after %v with %v", elapsed, err)
			}
			expectNoConnections(t, db)
		})
	}
	t.Run("while connecting", func(t *testing.T) {
		t.Parallel()
		server := newStallingPostgres(t)
		server.silent = true
		db, err := openToolboxSQLDB("postgres", server.url, 1, 1)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for name, timeout := range map[string]time.Duration{"request": limit, "background work": time.Hour} {
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			started := time.Now()
			err := db.PingContext(ctx)
			cancel()
			if elapsed := time.Since(started); err == nil || elapsed > min(timeout+postgresCancelGrace, postgresConnectTimeout)+2*time.Second {
				t.Errorf("%s: ended after %v with %v", name, elapsed, err)
			}
		}
	})
}

// The end of a context must not reach the next user of the connection.
func TestAPostgreSQLConnectionOutlivesTheContextOfAQuery(t *testing.T) {
	server := newStallingPostgres(t)
	db, err := openToolboxSQLDB("postgres", server.url, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// A session that is kept, like the one that holds an advisory lock.
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		t.Fatal(err)
	}
	cancel()
	time.Sleep(postgresCancelGrace + 200*time.Millisecond)
	if _, err := conn.ExecContext(t.Context(), "ROLLBACK"); err != nil {
		t.Fatalf("the kept session ended with the context of its first statement: %v", err)
	}
	_ = conn.Close()
	for range 3 {
		ctx, cancel := context.WithCancel(t.Context())
		var one int
		if err := db.QueryRowContext(ctx, "SELECT").Scan(&one); err != nil || one != 1 {
			t.Fatalf("got %d, %v", one, err)
		}
		cancel()
	}
	if len(server.sessions) != 1 {
		t.Errorf("%d connections were opened for one user after another", len(server.sessions))
	}
}

// A reservation has to outlive the request that made it: a new transfer code is
// stored under it after the game has answered, which may take longer.
func TestAReservationOutlivesTheRequestDeadline(t *testing.T) {
	dsn := os.Getenv("HARUKI_TEST_UPLOAD_ANALYTICS_DSN")
	if dsn == "" {
		t.Skip("set HARUKI_TEST_UPLOAD_ANALYTICS_DSN for PostgreSQL integration")
	}
	// Two pools, because one process also queues for its own reservations.
	open := func() *sql.DB {
		db, err := openToolboxSQLDB("postgres", dsn, 2, 2)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	const lock = "SELECT pg_advisory_xact_lock(hashtextextended($1, 452731))"
	db, other, owner := open(), open(), "user:"+rand.Text()
	request, deadline := context.WithCancel(t.Context())
	release, err := pgadvisory.Lock(request, db, lock, owner)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	deadline()
	time.Sleep(postgresCancelGrace + 500*time.Millisecond)

	reserve := func(wait time.Duration) error {
		ctx, cancel := context.WithTimeout(t.Context(), wait)
		defer cancel()
		unlock, err := pgadvisory.Lock(ctx, other, lock, owner)
		if err == nil {
			unlock()
		}
		return err
	}
	if err := reserve(300 * time.Millisecond); err == nil {
		t.Fatal("the reservation ended with the request")
	}
	release()
	if err := reserve(5 * time.Second); err != nil {
		t.Fatalf("the reservation stays after its release: %v", err)
	}
	if open := db.Stats().OpenConnections; open != 1 {
		t.Errorf("%d connections are open, want the one that held the reservation", open)
	}
}

func TestChecksAnswer503WhenTheUserStoreStalls(t *testing.T) {
	hydra := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"active":true,"sub":"identity","client_id":"client","scope":"user:read","token_use":"access_token"}`)
	}))
	t.Cleanup(hydra.Close)
	hydraConfig := oauth2.NewHydraConfig(oauth2.HydraConfigOptions{AdminURL: hydra.URL})
	signedIn := func(c fiber.Ctx) error { c.Locals("userID", "user"); return c.Next() }

	for name, tc := range map[string]struct {
		limit time.Duration
		check func(*api.HarukiToolboxRouterHelpers) []fiber.Handler
	}{
		"session": {api.IdentityCheckTimeout, func(helper *api.HarukiToolboxRouterHelpers) []fiber.Handler {
			sessions := api.NewSessionHandler(nil, "fixture-session-signing-key")
			sessions.KratosPublicURL, sessions.DBClient = "http://127.0.0.1:1", helper.DBManager.DB
			sessions.ConfigureAuthProxy(true, "X-Proxy-Secret", "fixture", "X-Identity", "", "", "", "")
			return []fiber.Handler{sessions.VerifySessionToken}
		}},
		"ban": {api.StoreCheckTimeout, func(helper *api.HarukiToolboxRouterHelpers) []fiber.Handler {
			return []fiber.Handler{signedIn, usercore.CheckUserNotBanned(helper)}
		}},
		"role": {api.StoreCheckTimeout, func(helper *api.HarukiToolboxRouterHelpers) []fiber.Handler {
			return []fiber.Handler{signedIn, admincore.RequireAdmin(helper)}
		}},
		"bearer": {5 * time.Second, func(helper *api.HarukiToolboxRouterHelpers) []fiber.Handler {
			return []fiber.Handler{oauth2.VerifyOAuth2Token(hydraConfig, helper.DBManager.DB, oauth2.ScopeUserRead, nil)}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := newStallingPostgres(t)
			db, err := openToolboxSQLDB("postgres", server.url, 1, 1)
			if err != nil {
				t.Fatal(err)
			}
			client := postgresql.NewClient(postgresql.Driver(entsql.OpenDB("postgres", db)))
			defer client.Close()
			app := fiber.New()
			for _, handler := range tc.check(&api.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{DB: client}}) {
				app.Use(handler)
			}
			app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(http.StatusNoContent) })
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("Authorization", "Bearer fixture")
			req.Header.Set("X-Proxy-Secret", "fixture")
			req.Header.Set("X-Identity", "identity")
			started := time.Now()
			resp, err := app.Test(req, fiber.TestConfig{Timeout: 30 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if elapsed := time.Since(started); resp.StatusCode != http.StatusServiceUnavailable || elapsed > tc.limit+postgresCancelGrace+3*time.Second {
				t.Fatalf("status %d after %v", resp.StatusCode, elapsed)
			}
			expectNoConnections(t, db)
		})
	}
}
