package userplaylists

import (
	"errors"
	"testing"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/DATA-DOG/go-sqlmock"
)

// The handler tests run on SQLite, which has no row locks. These pin the
// statements PostgreSQL gets: every write starts by locking the row that
// serializes it, before it reads anything it decides on.
func newPostgresMockStore(t *testing.T) (*store, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	client := postgresql.NewClient(postgresql.Driver(entsql.OpenDB(dialect.Postgres, db)))
	t.Cleanup(func() { _ = client.Close() })
	return &store{db: client}, mock
}

const (
	lockedPlaylistQuery = `^SELECT .+ FROM "playlists" WHERE "playlists"\."id" = \$1 AND "playlists"\."user_id" = \$2 LIMIT 2 FOR UPDATE$`
	lockedUserQuery     = `^SELECT "users"\."id" FROM "users" WHERE "users"\."id" = \$1 LIMIT 2 FOR NO KEY UPDATE$`
)

func TestPlaylistWritesLockThePlaylistRowFirst(t *testing.T) {
	const id = "0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b"
	ref := playlistRef{id: id}
	one := 1
	for name, write := range map[string]func(*store) error{
		"rename": func(s *store) error { _, err := s.rename(t.Context(), alice, ref, "name"); return err },
		"delete": func(s *store) error { return s.delete(t.Context(), alice, ref) },
		"add items": func(s *store) error {
			_, err := s.addItems(t.Context(), alice, ref, []itemInput{{MusicID: 1, Region: "jp"}})
			return err
		},
		"set vocal":   func(s *store) error { _, err := s.setVocal(t.Context(), alice, ref, 1, &one); return err },
		"remove item": func(s *store) error { _, err := s.removeItem(t.Context(), alice, ref, 1); return err },
		"reorder":     func(s *store) error { _, err := s.reorder(t.Context(), alice, ref, 1, []int{1}); return err },
	} {
		playlists, mock := newPostgresMockStore(t)
		mock.ExpectBegin()
		mock.ExpectQuery(lockedPlaylistQuery).WithArgs(id, alice).WillReturnRows(sqlmock.NewRows([]string{"id"}))
		mock.ExpectRollback()
		if err := write(playlists); !errors.Is(err, errPlaylistNotFound) {
			t.Fatalf("%s: %v", name, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestPlaylistCreationLocksTheUserRowFirst(t *testing.T) {
	playlists, mock := newPostgresMockStore(t)
	mock.ExpectBegin()
	mock.ExpectQuery(lockedUserQuery).WithArgs(alice).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectRollback()
	if _, err := playlists.create(t.Context(), alice, "name", nil); !errors.Is(err, errPlaylistNotFound) {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}

	// First use of the favorites alias: the playlist is looked up again under
	// the user lock before it is inserted.
	playlists, mock = newPostgresMockStore(t)
	refused := errors.New("insert refused")
	mock.ExpectBegin()
	mock.ExpectQuery(lockedPlaylistQuery).WithArgs(favoritesID(alice), alice).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectQuery(lockedUserQuery).WithArgs(alice).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(alice))
	mock.ExpectQuery(lockedPlaylistQuery).WithArgs(favoritesID(alice), alice).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectExec(`^INSERT INTO "playlists" `).WillReturnError(refused)
	mock.ExpectRollback()
	if _, err := playlists.addItems(t.Context(), alice, playlistRef{favorites: true}, []itemInput{{MusicID: 1, Region: "jp"}}); !errors.Is(err, refused) {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
