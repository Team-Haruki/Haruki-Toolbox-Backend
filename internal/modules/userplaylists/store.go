package userplaylists

import (
	"context"
	stdsql "database/sql"
	"slices"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/playlist"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/playlistitem"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
)

// store is the only code that reads or writes playlists. Every method takes
// the authenticated user's id and never returns another user's rows.
//
// Writes are serialized by row locks taken at the start of the transaction,
// always in the order user row, then playlist row:
//   - the playlist row, for every change to one playlist, so its limit check,
//     positions and revision are computed against committed state;
//   - the user row, for creating a playlist, so the per-user limit and the
//     single favorites playlist hold under concurrent first writes.
type store struct {
	db *postgresql.Client
}

// favoritesNamespace scopes the name-based UUID of a favorites playlist.
// Changing it would make every stored favorites playlist unreachable.
var favoritesNamespace = uuid.MustParse("49a6720a-f115-4340-8b71-b9a906b281ad")

// favoritesID derives a user's favorites playlist id from the user id, which
// makes the primary key the constraint that a user has only one. The user
// lock already keeps two first writes from both inserting it; the key refuses
// the second insert even from a writer that did not take that lock. Create a
// favorites playlist only through createFavorites.
func favoritesID(userID string) string {
	return uuid.NewSHA1(favoritesNamespace, []byte(userID)).String()
}

// storedNow is the current time at the precision PostgreSQL keeps, so a row
// answers with the same timestamps when it is created and when it is read.
func storedNow() time.Time {
	return time.Now().UTC().Truncate(time.Microsecond)
}

// lockRow adds a row lock on PostgreSQL. SQLite (tests) has no row locks and
// serializes writers itself.
func lockRow(strength sql.LockStrength) func(*sql.Selector) {
	return func(s *sql.Selector) {
		if s.Dialect() == dialect.Postgres {
			s.For(strength)
		}
	}
}

func (s *store) inTx(ctx context.Context, fn func(tx *postgresql.Tx) error) error {
	// A writer that waited for a lock must see what the previous holder
	// committed when it reads in its next statement.
	opts := &stdsql.TxOptions{}
	if s.db.PostgresSQLDB() != nil {
		opts.Isolation = stdsql.LevelReadCommitted
	}
	tx, err := s.db.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// inSnapshot runs reads that have to describe one committed state. Under read
// committed every statement sees the latest commit, so an answer built from
// several statements could pair one write's items with the revision, count or
// covers from before it.
func (s *store) inSnapshot(ctx context.Context, fn func(tx *postgresql.Tx) error) error {
	opts := &stdsql.TxOptions{}
	if s.db.PostgresSQLDB() != nil {
		opts.Isolation = stdsql.LevelRepeatableRead
		opts.ReadOnly = true
	}
	tx, err := s.db.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// lockUser reserves playlist creation for one user. NO KEY UPDATE conflicts
// with itself but not with the key-share lock foreign-key checks take, so
// unrelated inserts that reference the user are not held up.
func lockUser(ctx context.Context, tx *postgresql.Tx, userID string) error {
	_, err := tx.User.Query().
		Where(userSchema.IDEQ(userID), lockRow(sql.LockNoKeyUpdate)).
		OnlyID(ctx)
	if postgresql.IsNotFound(err) {
		return errPlaylistNotFound
	}
	return err
}

func createFavorites(ctx context.Context, tx *postgresql.Tx, userID string) (*postgresql.Playlist, error) {
	now := storedNow()
	return tx.Playlist.Create().
		SetID(favoritesID(userID)).
		SetUserID(userID).
		SetName(favoritesStoredName).
		SetKind(playlist.KindFavorites).
		SetCreatedAt(now).
		SetUpdatedAt(now).
		Save(ctx)
}

// lockFavorites returns the user's favorites playlist with its row locked,
// creating it under the user lock when it does not exist yet.
func lockFavorites(ctx context.Context, tx *postgresql.Tx, userID string) (*postgresql.Playlist, error) {
	locked := func() (*postgresql.Playlist, error) {
		return tx.Playlist.Query().
			Where(playlist.IDEQ(favoritesID(userID)), playlist.UserIDEQ(userID), lockRow(sql.LockUpdate)).
			Only(ctx)
	}
	row, err := locked()
	if !postgresql.IsNotFound(err) {
		return row, err
	}
	if err := lockUser(ctx, tx, userID); err != nil {
		return nil, err
	}
	if row, err = locked(); !postgresql.IsNotFound(err) {
		return row, err
	}
	return createFavorites(ctx, tx, userID)
}

// lockPlaylist resolves ref for the user and locks the playlist row. The row
// it returns is the committed state at the time the lock was granted.
func lockPlaylist(ctx context.Context, tx *postgresql.Tx, userID string, ref playlistRef) (*postgresql.Playlist, error) {
	if ref.favorites {
		return lockFavorites(ctx, tx, userID)
	}
	row, err := tx.Playlist.Query().
		Where(playlist.IDEQ(ref.id), playlist.UserIDEQ(userID), lockRow(sql.LockUpdate)).
		Only(ctx)
	if postgresql.IsNotFound(err) {
		return nil, errPlaylistNotFound
	}
	return row, err
}

func (s *store) ensureFavorites(ctx context.Context, userID string) (*postgresql.Playlist, error) {
	row, err := s.db.Playlist.Query().
		Where(playlist.IDEQ(favoritesID(userID)), playlist.UserIDEQ(userID)).
		Only(ctx)
	if !postgresql.IsNotFound(err) {
		return row, err
	}
	err = s.inTx(ctx, func(tx *postgresql.Tx) error {
		row, err = lockFavorites(ctx, tx, userID)
		return err
	})
	return row, err
}

func orderedItems(items *postgresql.PlaylistItemClient, playlistID string) *postgresql.PlaylistItemQuery {
	return items.Query().
		Where(playlistitem.PlaylistIDEQ(playlistID)).
		Order(playlistitem.ByPosition(), playlistitem.ByID())
}

func insertItems(ctx context.Context, tx *postgresql.Tx, playlistID string, items []itemInput, firstPosition int, addedAt time.Time) ([]*postgresql.PlaylistItem, error) {
	if len(items) == 0 {
		return nil, nil
	}
	builders := make([]*postgresql.PlaylistItemCreate, len(items))
	for i, item := range items {
		builders[i] = tx.PlaylistItem.Create().
			SetPlaylistID(playlistID).
			SetMusicID(item.MusicID).
			SetNillableVocalID(item.VocalID).
			SetRegion(item.Region).
			SetPosition(firstPosition + i).
			SetAddedAt(addedAt)
	}
	return tx.PlaylistItem.CreateBulk(builders...).Save(ctx)
}

func bumpRevision(ctx context.Context, tx *postgresql.Tx, playlistID string) (*postgresql.Playlist, error) {
	return tx.Playlist.UpdateOneID(playlistID).AddRevision(1).Save(ctx)
}

// summarize reads one playlist's count and covers inside the transaction that
// changed it, so they match the revision it returns.
func summarize(ctx context.Context, tx *postgresql.Tx, row *postgresql.Playlist) (playlistSummary, error) {
	count, err := tx.PlaylistItem.Query().Where(playlistitem.PlaylistIDEQ(row.ID)).Count(ctx)
	if err != nil {
		return playlistSummary{}, err
	}
	first, err := orderedItems(tx.PlaylistItem, row.ID).
		Limit(coverItemCount).
		Select(playlistitem.FieldMusicID, playlistitem.FieldRegion).
		All(ctx)
	if err != nil {
		return playlistSummary{}, err
	}
	covers := make([]coverItem, len(first))
	for i, item := range first {
		covers[i] = coverItem{MusicID: item.MusicID, Region: item.Region}
	}
	return buildSummary(row, count, covers), nil
}

// coverRows keeps the first coverItemCount items of each listed playlist, so
// the list reads every cover in one statement.
func coverRows(playlistIDs []string) func(*sql.Selector) {
	return func(s *sql.Selector) {
		ids := make([]any, len(playlistIDs))
		for i, id := range playlistIDs {
			ids[i] = id
		}
		const rank = "cover_rank"
		items := sql.Table(playlistitem.Table)
		ranked := sql.Dialect(s.Dialect()).
			Select(items.C(playlistitem.FieldID)).
			AppendSelectExprAs(
				sql.RowNumber().
					PartitionBy(playlistitem.FieldPlaylistID).
					OrderBy(playlistitem.FieldPosition, playlistitem.FieldID),
				rank,
			).
			From(items).
			Where(sql.In(items.C(playlistitem.FieldPlaylistID), ids...)).
			As("ranked_items")
		s.Where(sql.In(
			s.C(playlistitem.FieldID),
			sql.Dialect(s.Dialect()).
				Select(ranked.C(playlistitem.FieldID)).
				From(ranked).
				Where(sql.LTE(ranked.C(rank), coverItemCount)),
		))
	}
}

// list returns the user's playlists, favorites first and then oldest first.
// It costs a fixed number of statements whatever the number of playlists.
func (s *store) list(ctx context.Context, userID string, musicID *int) ([]playlistSummary, error) {
	// The favorites playlist is created before the snapshot is taken, so the
	// snapshot holds it.
	if _, err := s.ensureFavorites(ctx, userID); err != nil {
		return nil, err
	}
	var summaries []playlistSummary
	err := s.inSnapshot(ctx, func(tx *postgresql.Tx) error {
		var err error
		summaries, err = listIn(ctx, tx, userID, musicID)
		return err
	})
	return summaries, err
}

func listIn(ctx context.Context, tx *postgresql.Tx, userID string, musicID *int) ([]playlistSummary, error) {
	isFavorites := func(row *postgresql.Playlist) bool { return row.Kind == playlist.KindFavorites }
	rows, err := tx.Playlist.Query().
		Where(playlist.UserIDEQ(userID)).
		Order(playlist.ByCreatedAt(), playlist.ByID()).
		All(ctx)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(rows, func(a, b *postgresql.Playlist) int {
		switch {
		case isFavorites(a) == isFavorites(b):
			return 0
		case isFavorites(a):
			return -1
		default:
			return 1
		}
	})

	ids := make([]string, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	var counted []struct {
		PlaylistID string `sql:"playlist_id"`
		Count      int    `sql:"count"`
	}
	if err := tx.PlaylistItem.Query().
		Where(playlistitem.PlaylistIDIn(ids...)).
		GroupBy(playlistitem.FieldPlaylistID).
		Aggregate(postgresql.Count()).
		Scan(ctx, &counted); err != nil {
		return nil, err
	}
	counts := make(map[string]int, len(counted))
	for _, entry := range counted {
		counts[entry.PlaylistID] = entry.Count
	}
	first, err := tx.PlaylistItem.Query().
		Where(coverRows(ids)).
		Order(playlistitem.ByPlaylistID(), playlistitem.ByPosition(), playlistitem.ByID()).
		Select(playlistitem.FieldPlaylistID, playlistitem.FieldMusicID, playlistitem.FieldRegion).
		All(ctx)
	if err != nil {
		return nil, err
	}
	covers := make(map[string][]coverItem, len(rows))
	for _, item := range first {
		covers[item.PlaylistID] = append(covers[item.PlaylistID], coverItem{MusicID: item.MusicID, Region: item.Region})
	}
	var containing map[string]bool
	if musicID != nil {
		holders, err := tx.PlaylistItem.Query().
			Where(playlistitem.PlaylistIDIn(ids...), playlistitem.MusicIDEQ(*musicID)).
			Select(playlistitem.FieldPlaylistID).
			Strings(ctx)
		if err != nil {
			return nil, err
		}
		containing = make(map[string]bool, len(holders))
		for _, id := range holders {
			containing[id] = true
		}
	}

	summaries := make([]playlistSummary, len(rows))
	for i, row := range rows {
		summaries[i] = buildSummary(row, counts[row.ID], covers[row.ID])
		if musicID != nil {
			contains := containing[row.ID]
			summaries[i].ContainsMusic = &contains
		}
	}
	return summaries, nil
}

func (s *store) detail(ctx context.Context, userID string, ref playlistRef) (playlistDetail, error) {
	id := ref.id
	if ref.favorites {
		// Created before the snapshot is taken, so the snapshot holds it.
		favorites, err := s.ensureFavorites(ctx, userID)
		if err != nil {
			return playlistDetail{}, err
		}
		id = favorites.ID
	}
	// One snapshot for the row and its items: the revision in the answer is
	// the revision of the order in the answer, so a reorder based on it is not
	// refused for a write that the answer already shows.
	var detail playlistDetail
	err := s.inSnapshot(ctx, func(tx *postgresql.Tx) error {
		row, err := tx.Playlist.Query().
			Where(playlist.IDEQ(id), playlist.UserIDEQ(userID)).
			Only(ctx)
		if postgresql.IsNotFound(err) {
			return errPlaylistNotFound
		}
		if err != nil {
			return err
		}
		items, err := orderedItems(tx.PlaylistItem, row.ID).All(ctx)
		if err != nil {
			return err
		}
		detail = buildDetail(row, items)
		return nil
	})
	return detail, err
}

func (s *store) create(ctx context.Context, userID, name string, items []itemInput) (playlistDetail, error) {
	var detail playlistDetail
	err := s.inTx(ctx, func(tx *postgresql.Tx) error {
		if err := lockUser(ctx, tx, userID); err != nil {
			return err
		}
		// The favorites playlist takes its place in the limit before any
		// other playlist can, so creating it later is never refused.
		hasFavorites, err := tx.Playlist.Query().
			Where(playlist.IDEQ(favoritesID(userID)), playlist.UserIDEQ(userID)).
			Exist(ctx)
		if err != nil {
			return err
		}
		if !hasFavorites {
			if _, err := createFavorites(ctx, tx, userID); err != nil {
				return err
			}
		}
		count, err := tx.Playlist.Query().Where(playlist.UserIDEQ(userID)).Count(ctx)
		if err != nil {
			return err
		}
		if count >= MaxPlaylistsPerUser {
			return errPlaylistLimit
		}
		id, err := uuid.NewV7()
		if err != nil {
			return err
		}
		now := storedNow()
		row, err := tx.Playlist.Create().
			SetID(id.String()).
			SetUserID(userID).
			SetName(name).
			SetKind(playlist.KindNormal).
			SetCreatedAt(now).
			SetUpdatedAt(now).
			Save(ctx)
		if err != nil {
			return err
		}
		created, err := insertItems(ctx, tx, row.ID, items, 0, now)
		if err != nil {
			return err
		}
		detail = buildDetail(row, created)
		return nil
	})
	return detail, err
}

func (s *store) rename(ctx context.Context, userID string, ref playlistRef, name string) (playlistSummary, error) {
	if ref.favorites {
		return playlistSummary{}, errFavoritesRename
	}
	var summary playlistSummary
	err := s.inTx(ctx, func(tx *postgresql.Tx) error {
		row, err := lockPlaylist(ctx, tx, userID, ref)
		if err != nil {
			return err
		}
		if row.Kind == playlist.KindFavorites {
			return errFavoritesRename
		}
		if row.Name != name {
			if row, err = tx.Playlist.UpdateOneID(row.ID).SetName(name).AddRevision(1).Save(ctx); err != nil {
				return err
			}
		}
		summary, err = summarize(ctx, tx, row)
		return err
	})
	return summary, err
}

func (s *store) delete(ctx context.Context, userID string, ref playlistRef) error {
	if ref.favorites {
		return errFavoritesDelete
	}
	return s.inTx(ctx, func(tx *postgresql.Tx) error {
		row, err := lockPlaylist(ctx, tx, userID, ref)
		if err != nil {
			return err
		}
		if row.Kind == playlist.KindFavorites {
			return errFavoritesDelete
		}
		// The items go with the playlist (ON DELETE CASCADE).
		return tx.Playlist.DeleteOneID(row.ID).Exec(ctx)
	})
}

// addItems appends the songs the playlist does not hold yet, in request
// order, and reports the rest as skipped. It writes nothing when the result
// would exceed the item limit.
func (s *store) addItems(ctx context.Context, userID string, ref playlistRef, items []itemInput) (addItemsResponse, error) {
	response := addItemsResponse{Added: []int{}, Skipped: []int{}}
	err := s.inTx(ctx, func(tx *postgresql.Tx) error {
		row, err := lockPlaylist(ctx, tx, userID, ref)
		if err != nil {
			return err
		}
		stored, err := tx.PlaylistItem.Query().
			Where(playlistitem.PlaylistIDEQ(row.ID)).
			Select(playlistitem.FieldMusicID, playlistitem.FieldPosition).
			All(ctx)
		if err != nil {
			return err
		}
		held := make(map[int]struct{}, len(stored))
		next := 0
		for _, item := range stored {
			held[item.MusicID] = struct{}{}
			next = max(next, item.Position+1)
		}
		fresh := make([]itemInput, 0, len(items))
		for _, item := range items {
			if _, ok := held[item.MusicID]; ok {
				response.Skipped = append(response.Skipped, item.MusicID)
				continue
			}
			fresh = append(fresh, item)
			response.Added = append(response.Added, item.MusicID)
		}
		if len(stored)+len(fresh) > MaxItemsPerPlaylist {
			return errItemLimit
		}
		if len(fresh) > 0 {
			if _, err := insertItems(ctx, tx, row.ID, fresh, next, storedNow()); err != nil {
				return err
			}
			if row, err = bumpRevision(ctx, tx, row.ID); err != nil {
				return err
			}
		}
		response.Playlist, err = summarize(ctx, tx, row)
		return err
	})
	return response, err
}

func (s *store) setVocal(ctx context.Context, userID string, ref playlistRef, musicID int, vocalID *int) (playlistItem, error) {
	var result playlistItem
	err := s.inTx(ctx, func(tx *postgresql.Tx) error {
		row, err := lockPlaylist(ctx, tx, userID, ref)
		if err != nil {
			return err
		}
		item, err := tx.PlaylistItem.Query().
			Where(playlistitem.PlaylistIDEQ(row.ID), playlistitem.MusicIDEQ(musicID)).
			Only(ctx)
		if postgresql.IsNotFound(err) {
			return errItemNotFound
		}
		if err != nil {
			return err
		}
		unchanged := (item.VocalID == nil && vocalID == nil) ||
			(item.VocalID != nil && vocalID != nil && *item.VocalID == *vocalID)
		if !unchanged {
			update := tx.PlaylistItem.UpdateOneID(item.ID)
			if vocalID == nil {
				update.ClearVocalID()
			} else {
				update.SetVocalID(*vocalID)
			}
			if item, err = update.Save(ctx); err != nil {
				return err
			}
			if _, err := bumpRevision(ctx, tx, row.ID); err != nil {
				return err
			}
		}
		result = buildItem(item)
		return nil
	})
	return result, err
}

func (s *store) removeItem(ctx context.Context, userID string, ref playlistRef, musicID int) (playlistSummary, error) {
	var summary playlistSummary
	err := s.inTx(ctx, func(tx *postgresql.Tx) error {
		row, err := lockPlaylist(ctx, tx, userID, ref)
		if err != nil {
			return err
		}
		removed, err := tx.PlaylistItem.Delete().
			Where(playlistitem.PlaylistIDEQ(row.ID), playlistitem.MusicIDEQ(musicID)).
			Exec(ctx)
		if err != nil {
			return err
		}
		if removed == 0 {
			return errItemNotFound
		}
		if row, err = bumpRevision(ctx, tx, row.ID); err != nil {
			return err
		}
		summary, err = summarize(ctx, tx, row)
		return err
	})
	return summary, err
}

// reorder applies musicIDs as the new order. It is the one write that needs
// the caller's revision: an order computed from an older state would silently
// undo another device's reorder.
func (s *store) reorder(ctx context.Context, userID string, ref playlistRef, revision int, musicIDs []int) (playlistDetail, error) {
	var detail playlistDetail
	err := s.inTx(ctx, func(tx *postgresql.Tx) error {
		row, err := lockPlaylist(ctx, tx, userID, ref)
		if err != nil {
			return err
		}
		if row.Revision != revision {
			return errRevisionConflict
		}
		current, err := orderedItems(tx.PlaylistItem, row.ID).All(ctx)
		if err != nil {
			return err
		}
		if len(current) != len(musicIDs) {
			return errRevisionConflict
		}
		byMusicID := make(map[int]*postgresql.PlaylistItem, len(current))
		for _, item := range current {
			byMusicID[item.MusicID] = item
		}
		reordered := make([]*postgresql.PlaylistItem, len(musicIDs))
		changed := false
		for i, musicID := range musicIDs {
			item, ok := byMusicID[musicID]
			if !ok {
				// Not in the playlist, or listed twice.
				return errRevisionConflict
			}
			delete(byMusicID, musicID)
			reordered[i] = item
			changed = changed || current[i] != item
		}
		if changed {
			// Two statements whatever the size of the move: the rows are
			// written again in the new order, keeping everything but their
			// position.
			if _, err := tx.PlaylistItem.Delete().Where(playlistitem.PlaylistIDEQ(row.ID)).Exec(ctx); err != nil {
				return err
			}
			builders := make([]*postgresql.PlaylistItemCreate, len(reordered))
			for i, item := range reordered {
				builders[i] = tx.PlaylistItem.Create().
					SetPlaylistID(row.ID).
					SetMusicID(item.MusicID).
					SetNillableVocalID(item.VocalID).
					SetRegion(item.Region).
					SetPosition(i).
					SetAddedAt(item.AddedAt)
			}
			if reordered, err = tx.PlaylistItem.CreateBulk(builders...).Save(ctx); err != nil {
				return err
			}
			if row, err = bumpRevision(ctx, tx, row.ID); err != nil {
				return err
			}
		}
		detail = buildDetail(row, reordered)
		return nil
	})
	return detail, err
}
