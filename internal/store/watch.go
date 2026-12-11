package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"dropwatch/internal/model"
)

const watchSchema = `
CREATE INDEX IF NOT EXISTS idx_rg_id ON release_groups(id);
CREATE TABLE IF NOT EXISTS dump_settings (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS dump_baselines (
	artist_id TEXT PRIMARY KEY,
	created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS dump_seen (
	artist_id TEXT NOT NULL,
	rg_id TEXT NOT NULL,
	PRIMARY KEY (artist_id, rg_id)
);
CREATE TABLE IF NOT EXISTS release_notifications (
	id INTEGER PRIMARY KEY,
	artist_id TEXT NOT NULL,
	rg_id TEXT NOT NULL,
	title TEXT NOT NULL,
	release_date TEXT NOT NULL,
	kind TEXT NOT NULL,
	available_at TEXT NOT NULL,
	unread INTEGER NOT NULL DEFAULT 1,
	pushed_at TEXT,
	wished_at TEXT,
	UNIQUE (rg_id, kind)
);
CREATE INDEX IF NOT EXISTS idx_notification_due ON release_notifications(available_at);
`

func (s *Store) LoadDumpSetting(key string, value any) error {
	var raw string
	err := s.db.QueryRow(`SELECT value FROM dump_settings WHERE key = ?`, key).Scan(&raw)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(raw), value)
}

func (s *Store) SaveDumpSetting(key string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO dump_settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, string(raw))
	return err
}

func (s *Store) HasDumpBaseline(artistID string) (bool, error) {
	var exists bool
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM dump_baselines WHERE artist_id = ?)`, artistID).Scan(&exists)
	return exists, err
}

// ApplyDump updates the tracked subset and its notification baseline in one
// transaction. Dump refreshes are additive: ownership, aliases, Discogs data and
// groups absent from a snapshot survive. A failed/cancelled scan never calls this.
func (s *Store) ApplyDump(ctx context.Context, tracked map[string]bool, groups map[string][]model.ReleaseGroup, now time.Time, loc *time.Location) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	upsert, err := tx.PrepareContext(ctx, `INSERT INTO release_groups
		(id, artist_id, title, norm_title, primary_type, secondary_types, first_release_date, mbid, sources, state)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'musicbrainz',
			COALESCE((SELECT state FROM release_groups WHERE id = ? AND state != '' LIMIT 1), ''))
		ON CONFLICT(artist_id, id) DO UPDATE SET
			title = excluded.title, norm_title = excluded.norm_title,
			primary_type = excluded.primary_type, secondary_types = excluded.secondary_types,
			first_release_date = excluded.first_release_date, mbid = excluded.mbid,
			sources = CASE WHEN instr(',' || release_groups.sources || ',', ',musicbrainz,') > 0 THEN release_groups.sources
				WHEN release_groups.sources = '' THEN 'musicbrainz' ELSE release_groups.sources || ',musicbrainz' END`)
	if err != nil {
		return err
	}
	defer upsert.Close()
	markSeen, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO dump_seen (artist_id, rg_id) VALUES (?, ?)`)
	if err != nil {
		return err
	}
	defer markSeen.Close()
	notify, err := tx.PrepareContext(ctx, `INSERT INTO release_notifications
		(artist_id, rg_id, title, release_date, kind, available_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(rg_id, kind) DO UPDATE SET title = excluded.title, release_date = excluded.release_date,
			available_at = excluded.available_at WHERE release_notifications.available_at > ?`)
	if err != nil {
		return err
	}
	defer notify.Close()
	stamp := now.UTC().Format(time.RFC3339)
	for artistID := range tracked {
		var exists, baseline bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artists WHERE id = ?),
			EXISTS(SELECT 1 FROM dump_baselines WHERE artist_id = ?)`, artistID, artistID).Scan(&exists, &baseline); err != nil {
			return err
		}
		if !exists { // The artist may have been untracked during the download.
			continue
		}
		for _, g := range groups[artistID] {
			if _, err := upsert.ExecContext(ctx, g.ID, artistID, g.Title, g.NormTitle, g.PrimaryType,
				strings.Join(g.SecondaryTypes, ","), g.FirstReleaseDate, g.MBID, g.ID); err != nil {
				return err
			}
			result, err := markSeen.ExecContext(ctx, artistID, g.ID)
			if err != nil {
				return err
			}
			added, err := result.RowsAffected()
			if err != nil {
				return err
			}
			// Date-only releases become due at midnight in the selected timezone.
			// Partial dates can announce upcoming music but never invent a day.
			date, dateEnd, precise := releaseDateRange(g.FirstReleaseDate, loc)
			eligible := len(g.SecondaryTypes) == 0 && (g.PrimaryType == "Album" || g.PrimaryType == "EP" || g.PrimaryType == "Single")
			recent := !date.IsZero() && !dateEnd.Before(now.AddDate(0, 0, -30))
			if precise && eligible && recent {
				// A release may be moved earlier as well as postponed. Only adjust
				// reminders that have not become visible yet.
				if _, err := tx.ExecContext(ctx, `UPDATE release_notifications SET title = ?, release_date = ?, available_at = ?
					WHERE rg_id = ? AND kind = 'released' AND available_at > ?`,
					g.Title, g.FirstReleaseDate, date.UTC().Format(time.RFC3339), g.ID, stamp); err != nil {
					return err
				}
			} else {
				if _, err := tx.ExecContext(ctx, `DELETE FROM release_notifications WHERE rg_id = ? AND kind = 'released' AND available_at > ?`, g.ID, stamp); err != nil {
					return err
				}
			}
			if !eligible || !recent {
				continue // Historic additions and undated records aren't new releases.
			}
			if baseline && added > 0 {
				kind := "new"
				if date.After(now) {
					kind = "upcoming"
				}
				if _, err := notify.ExecContext(ctx, artistID, g.ID, g.Title, g.FirstReleaseDate, kind, stamp, stamp); err != nil {
					return err
				}
			} else if !baseline && !date.After(now) {
				// An artist's first snapshot still announces what came out in the
				// recent window; otherwise the list stays empty until the next dump.
				if _, err := notify.ExecContext(ctx, artistID, g.ID, g.Title, g.FirstReleaseDate, "new", date.UTC().Format(time.RFC3339), stamp); err != nil {
					return err
				}
			}
			if precise && date.After(now) {
				if _, err := notify.ExecContext(ctx, artistID, g.ID, g.Title, g.FirstReleaseDate, "released", date.UTC().Format(time.RFC3339), stamp); err != nil {
					return err
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO dump_baselines (artist_id, created_at) VALUES (?, ?)`, artistID, stamp); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// BackfillBaselineReleases announces recent releases for artists whose
// baseline was taken before first snapshots did so. It runs once per database.
func (s *Store) BackfillBaselineReleases(now time.Time, loc *time.Location) error {
	var done bool
	if err := s.LoadDumpSetting("baseline_backfill", &done); err != nil || done {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT g.artist_id, g.id, g.title, g.first_release_date
		FROM release_groups g JOIN dump_baselines b ON b.artist_id = g.artist_id
		WHERE g.secondary_types = '' AND g.primary_type IN ('Album', 'EP', 'Single')`)
	if err != nil {
		return err
	}
	type pending struct{ artistID, id, title, date, at string }
	var due []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.artistID, &p.id, &p.title, &p.date); err != nil {
			rows.Close()
			return err
		}
		date, dateEnd, _ := releaseDateRange(p.date, loc)
		if date.IsZero() || dateEnd.Before(now.AddDate(0, 0, -30)) || date.After(now) {
			continue
		}
		p.at = date.UTC().Format(time.RFC3339)
		due = append(due, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, p := range due {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO release_notifications
			(artist_id, rg_id, title, release_date, kind, available_at) VALUES (?, ?, ?, ?, 'new', ?)`,
			p.artistID, p.id, p.title, p.date, p.at); err != nil {
			return err
		}
	}
	raw, _ := json.Marshal(true)
	if _, err := tx.Exec(`INSERT INTO dump_settings (key, value) VALUES ('baseline_backfill', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, string(raw)); err != nil {
		return err
	}
	return tx.Commit()
}

func releaseDateRange(value string, loc *time.Location) (time.Time, time.Time, bool) {
	for _, layout := range []string{"2006-01-02", "2006-01", "2006"} {
		if len(value) != len(layout) {
			continue
		}
		start, err := time.ParseInLocation(layout, value, loc)
		if err != nil {
			break
		}
		switch layout {
		case "2006-01-02":
			return start, start.AddDate(0, 0, 1), true
		case "2006-01":
			return start, start.AddDate(0, 1, 0), false
		default:
			return start, start.AddDate(1, 0, 0), false
		}
	}
	return time.Time{}, time.Time{}, false
}

// notDismissed hides releases the user already owns or chose to ignore,
// checked at read time so a later library sync clears them too.
const notDismissed = `NOT EXISTS (SELECT 1 FROM release_groups g WHERE g.id = n.rg_id AND g.state IN ('owned', 'ignored'))`

// notificationType is the release group's primary type; every copy of a
// shared group carries the same one.
const notificationType = `COALESCE((SELECT g.primary_type FROM release_groups g WHERE g.id = n.rg_id LIMIT 1), '')`

// typeFilter restricts notifications to the given types (Album, EP, Single,
// Upcoming); none means all. Primary types select which release types match;
// Upcoming controls whether kind='upcoming' announcements are included.
func typeFilter(types []string) (string, []any) {
	if len(types) == 0 {
		return "", nil
	}
	var primary []any
	wantUpcoming := false
	for _, t := range types {
		if t == "Upcoming" {
			wantUpcoming = true
		} else {
			primary = append(primary, t)
		}
	}
	if len(primary) == 0 {
		return " AND n.kind = 'upcoming'", nil
	}
	clause := " AND " + notificationType + " IN (?" + strings.Repeat(", ?", len(primary)-1) + ")"
	if !wantUpcoming {
		clause += " AND n.kind != 'upcoming'"
	}
	return clause, primary
}

// Notifications returns the due notifications of the given primary types (all
// when empty), newest first, with the unread count over the same selection.
func (s *Store) Notifications(now time.Time, types []string) ([]model.ReleaseNotification, int, error) {
	stamp := now.UTC().Format(time.RFC3339)
	filter, filterArgs := typeFilter(types)
	var unread int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM release_notifications n JOIN artists a ON a.id = n.artist_id
		WHERE n.available_at <= ? AND n.unread = 1 AND `+notDismissed+filter, append([]any{stamp}, filterArgs...)...).Scan(&unread); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.Query(`SELECT n.id, n.artist_id, a.name, n.rg_id, n.title, n.release_date, n.kind, `+notificationType+`, n.unread
		FROM release_notifications n JOIN artists a ON a.id = n.artist_id
		WHERE n.available_at <= ? AND `+notDismissed+filter+` ORDER BY n.available_at DESC, n.id DESC LIMIT 200`, append([]any{stamp}, filterArgs...)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []model.ReleaseNotification{}
	for rows.Next() {
		var n model.ReleaseNotification
		if err := rows.Scan(&n.ID, &n.ArtistID, &n.ArtistName, &n.ReleaseID, &n.Title, &n.ReleaseDate, &n.Kind, &n.PrimaryType, &n.Unread); err != nil {
			return nil, 0, err
		}
		out = append(out, n)
	}
	return out, unread, rows.Err()
}

// ReadNotifications marks the due notifications of the given primary types
// (all when empty) read.
func (s *Store) ReadNotifications(now time.Time, types []string) error {
	filter, filterArgs := typeFilter(types)
	_, err := s.db.Exec(`UPDATE release_notifications AS n SET unread = 0 WHERE n.available_at <= ?`+filter,
		append([]any{now.UTC().Format(time.RFC3339)}, filterArgs...)...)
	return err
}

// KnownReleaseGroups maps every stored release group to the artists it is
// stored under (several for collaborations).
func (s *Store) KnownReleaseGroups() (map[string][]string, error) {
	rows, err := s.db.Query(`SELECT id, artist_id FROM release_groups`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var rg, artist string
		if err := rows.Scan(&rg, &artist); err != nil {
			return nil, err
		}
		out[rg] = append(out[rg], artist)
	}
	return out, rows.Err()
}

// ApplyReleaseTitles replaces the release-title aliases of each given release
// group (for every artist it is stored under) in one transaction. Groups not
// in the map keep theirs: they may be newer than the dump.
func (s *Store) ApplyReleaseTitles(ctx context.Context, titles map[string][]Alias) error {
	known, err := s.KnownReleaseGroups()
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	del, err := tx.PrepareContext(ctx, `DELETE FROM release_aliases WHERE artist_id = ? AND rg_id = ?`)
	if err != nil {
		return err
	}
	defer del.Close()
	ins, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO release_aliases (artist_id, rg_id, norm_title, release_mbid) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer ins.Close()
	for rg, aliases := range titles {
		for _, artist := range known[rg] {
			if _, err := del.ExecContext(ctx, artist, rg); err != nil {
				return err
			}
			for _, a := range aliases {
				if _, err := ins.ExecContext(ctx, artist, rg, a.NormTitle, a.ReleaseMBID); err != nil {
					return err
				}
			}
		}
	}
	return tx.Commit()
}

// ReadNotification marks one notification read; false if there is none with
// that id.
func (s *Store) ReadNotification(id int64) (bool, error) {
	return s.setNotificationUnread(id, false)
}

// UnreadNotification marks one notification unread again; false if there is
// none with that id.
func (s *Store) UnreadNotification(id int64) (bool, error) {
	return s.setNotificationUnread(id, true)
}

func (s *Store) setNotificationUnread(id int64, unread bool) (bool, error) {
	val := 0
	if unread {
		val = 1
	}
	res, err := s.db.Exec(`UPDATE release_notifications SET unread = ? WHERE id = ?`, val, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// addPushedColumn adds release_notifications.pushed_at to databases created
// before push notifications existed.
func addPushedColumn(db *sql.DB) error {
	return addNotificationColumn(db, "pushed_at")
}

// addWishedColumn adds release_notifications.wished_at to databases created
// before Karma auto-wishlist support existed.
func addWishedColumn(db *sql.DB) error {
	return addNotificationColumn(db, "wished_at")
}

func addNotificationColumn(db *sql.DB, col string) error {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('release_notifications') WHERE name = ?`, col).Scan(&n); err != nil || n > 0 {
		return err
	}
	_, err := db.Exec(`ALTER TABLE release_notifications ADD COLUMN ` + col + ` TEXT`)
	return err
}

// PendingPushes returns due notifications that haven't been pushed yet and
// became due at or after since (when pushing was switched on), oldest first.
// Releases already owned or ignored are left out.
func (s *Store) PendingPushes(now, since time.Time) ([]model.ReleaseNotification, error) {
	return s.pendingNotifications("pushed_at", now, since)
}

// PendingWishes returns due notifications that haven't been added to Karma's
// wishlist yet and became due at or after since, oldest first. Releases
// already owned or ignored are left out.
func (s *Store) PendingWishes(now, since time.Time) ([]model.ReleaseNotification, error) {
	return s.pendingNotifications("wished_at", now, since)
}

func (s *Store) pendingNotifications(col string, now, since time.Time) ([]model.ReleaseNotification, error) {
	rows, err := s.db.Query(`SELECT n.id, n.artist_id, a.name, n.rg_id, n.title, n.release_date, n.kind, `+notificationType+`, n.unread
		FROM release_notifications n JOIN artists a ON a.id = n.artist_id
		WHERE n.`+col+` IS NULL AND n.available_at <= ? AND n.available_at >= ? AND `+notDismissed+`
		ORDER BY n.available_at, n.id`, now.UTC().Format(time.RFC3339), since.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.ReleaseNotification
	for rows.Next() {
		var n model.ReleaseNotification
		if err := rows.Scan(&n.ID, &n.ArtistID, &n.ArtistName, &n.ReleaseID, &n.Title, &n.ReleaseDate, &n.Kind, &n.PrimaryType, &n.Unread); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// MarkPushed records that these notifications were pushed (or deliberately
// skipped), so they are never sent again.
func (s *Store) MarkPushed(ids []int64, now time.Time) error {
	return s.markNotifications("pushed_at", ids, now)
}

// MarkWished records that these notifications were added to Karma's wishlist
// (or deliberately skipped), so they are never sent again.
func (s *Store) MarkWished(ids []int64, now time.Time) error {
	return s.markNotifications("wished_at", ids, now)
}

func (s *Store) markNotifications(col string, ids []int64, now time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stamp := now.UTC().Format(time.RFC3339)
	for _, id := range ids {
		if _, err := tx.Exec(`UPDATE release_notifications SET `+col+` = ? WHERE id = ?`, stamp, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
