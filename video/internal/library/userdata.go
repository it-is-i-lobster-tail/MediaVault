package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarydb"
)

// SetPlayed marks a visible item played or unplayed for a.UserID. On a
// container it applies to every playable leaf below, in one transaction.
// Marking an unplayed item played clears the resume position, adds one to
// the play count and sets last_played_at; re-marking an already played item
// leaves the play count as it is (it still clears the position and moves
// last_played_at). Favourite state and its ordering are not touched.
// Returns the item's new user data.
func (s *Store) SetPlayed(ctx context.Context, a access.Set, itemID string, played bool) (UserData, error) {
	ud, _, err := s.SetPlayedAt(ctx, a, itemID, played, nil)
	return ud, err
}

// SetPlayedAt is SetPlayed for a change that happened at *at (unix ms) on
// the device, nil meaning now. Each leaf is compared on its own (see
// effectiveTime): a leaf whose last applied played-state change is later
// than the change keeps its state. changed reports whether any leaf
// changed; the user data returned is the item's current one either way.
func (s *Store) SetPlayedAt(ctx context.Context, a access.Set, itemID string, played bool, at *int64) (ud UserData, changed bool, err error) {
	if a.UserID == "" {
		return UserData{}, false, invalid("user data needs a user")
	}
	if at != nil && *at < 0 {
		return UserData{}, false, invalid("at must not be negative")
	}
	it, err := s.loadSummary(ctx, a, itemID)
	if err != nil {
		return UserData{}, false, err
	}
	now := s.nowMs()
	eff := effectiveTime(at, now)
	err = s.tx(ctx, func(q *librarydb.Queries, _ *sql.Tx) error {
		targets := []string{itemID}
		if isContainer(it.Kind) {
			if targets, err = q.ListPlayableLeaves(ctx, nullStr(itemID)); err != nil {
				return fmt.Errorf("library: list leaves: %w", err)
			}
		}
		for _, id := range targets {
			if at != nil {
				last, err := q.GetProgressAt(ctx, librarydb.GetProgressAtParams{UserID: a.UserID, ItemID: id})
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("library: read progress time: %w", err)
				}
				if older(eff, last) {
					continue
				}
			}
			err := q.SetLeafPlayed(ctx, librarydb.SetLeafPlayedParams{UserID: a.UserID, ItemID: id, Played: boolInt(played), At: eff, Now: now})
			if err != nil {
				return dbErr("set played", err)
			}
			changed = true
		}
		return nil
	})
	if err != nil {
		return UserData{}, false, err
	}
	ud, err = s.userData(ctx, a, itemID)
	return ud, changed, err
}

// effectiveTime is when a played-state change counts as made: the device's
// time when it sent one, but never later than the server's clock, so a
// device with a fast clock cannot hold back later changes (and a change
// sent without a time, which takes the clock, is never older than the
// last one applied).
func effectiveTime(at *int64, now int64) int64 {
	if at == nil {
		return now
	}
	return min(*at, now)
}

// older reports whether a change effective at eff is older than the last
// applied one (progress_at; NULL: none recorded, so any change applies).
// Equal times apply: the later request wins.
func older(eff int64, last sql.NullInt64) bool {
	return last.Valid && eff < last.Int64
}

// SetFavourite marks a visible item a favourite of a.UserID, or not. The
// time it became a favourite orders the home screen's favourites row and is
// kept while it stays a favourite.
func (s *Store) SetFavourite(ctx context.Context, a access.Set, itemID string, favourite bool) (UserData, error) {
	if a.UserID == "" {
		return UserData{}, invalid("user data needs a user")
	}
	if _, err := s.loadSummary(ctx, a, itemID); err != nil {
		return UserData{}, err
	}
	err := s.tx(ctx, func(q *librarydb.Queries, _ *sql.Tx) error {
		return q.SetFavourite(ctx, librarydb.SetFavouriteParams{UserID: a.UserID, ItemID: itemID, Favourite: boolInt(favourite), Now: s.nowMs()})
	})
	if err != nil {
		return UserData{}, dbErr("set favourite", err)
	}
	return s.userData(ctx, a, itemID)
}

func (s *Store) userData(ctx context.Context, a access.Set, itemID string) (UserData, error) {
	it, err := s.loadSummary(ctx, a, itemID)
	if err != nil {
		return UserData{}, err
	}
	return it.UserData, nil
}

// Progress thresholds (see SetProgress).
const (
	progressStartMinMs   = 30_000 // positions below this are an accidental start
	progressStartPercent = 5      // ... as are positions below this share of the duration
	progressDonePercent  = 90     // at or past this share the item counts as played
)

// MaxUnknownDurationPositionMs is the largest position accepted for an item
// whose duration is unknown (48 hours). With no duration to clamp to, a
// larger value can only be a client bug, and storing it would send the next
// play there.
const MaxUnknownDurationPositionMs = 48 * 3600 * 1000

// ProgressResult is the outcome of SetProgress.
type ProgressResult struct {
	// UserData is the item's user data after the write.
	UserData UserData
	// Finished reports that the position reached the end zone and the item
	// was marked played.
	Finished bool
	// Counted reports that this write added one to the play count.
	Counted bool
	// Skipped reports that the change was older than the item's last
	// applied played-state change and was not applied (SetProgressAt).
	Skipped bool
}

// SetProgress records a playback position of a visible playable item (movie,
// episode, video, extra) for a.UserID and sets last_played_at. durationMs is
// the media's duration; 0 falls back to the item's runtime. A negative
// position is ErrInvalid. With a known duration, a position beyond it is
// clamped to it; with none, a position above MaxUnknownDurationPositionMs is
// ErrInvalid and the item is never marked played by position. The position
// is then classified:
//
//   - In the end zone (at least 90% of a known duration): the item is
//     marked played, the resume position cleared, and, if countPlay is set,
//     the play count goes up by one. The playback service passes countPlay only until a play
//     session has counted once; a manual report always passes it.
//   - In the start zone (below 30 s or below 5% of the duration): an item
//     with no resume position keeps none, so an accidental start does not
//     create a continue-watching entry; an item that has one moves it to the
//     reported position (the viewer went back to the start on purpose).
//   - Otherwise the position is stored.
//
// Outside the end zone the played flag and play count are not touched, so
// rewatching a played item does not unmark it. Favourite state is never
// touched. Containers are ErrInvalid; an item the caller cannot see is
// ErrNotFound.
func (s *Store) SetProgress(ctx context.Context, a access.Set, itemID string, positionMs, durationMs int64, countPlay bool) (ProgressResult, error) {
	return s.SetProgressWith(ctx, a, itemID, positionMs, durationMs, countPlay, nil)
}

// SetProgressWith is SetProgress that also runs within, when not nil,
// inside the same write transaction after the progress is written, with
// the outcome so far (UserData is not filled yet). An error from within
// rolls the progress back. The playback service uses it to update its
// play session in the same commit.
func (s *Store) SetProgressWith(ctx context.Context, a access.Set, itemID string, positionMs, durationMs int64, countPlay bool,
	within func(tx *sql.Tx, res ProgressResult) error) (ProgressResult, error) {
	return s.setProgress(ctx, a, itemID, positionMs, durationMs, countPlay, nil, within)
}

// SetProgressAt is SetProgress for a change that happened at *at (unix
// ms) on the device, nil meaning now: a change older than the item's last
// applied played-state change is not applied (Skipped, with the current
// user data), and an applied one dates last_played_at at the change.
func (s *Store) SetProgressAt(ctx context.Context, a access.Set, itemID string, positionMs, durationMs int64, countPlay bool, at *int64) (ProgressResult, error) {
	if at != nil && *at < 0 {
		return ProgressResult{}, invalid("at must not be negative")
	}
	return s.setProgress(ctx, a, itemID, positionMs, durationMs, countPlay, at, nil)
}

func (s *Store) setProgress(ctx context.Context, a access.Set, itemID string, positionMs, durationMs int64, countPlay bool, at *int64,
	within func(tx *sql.Tx, res ProgressResult) error) (ProgressResult, error) {
	if a.UserID == "" {
		return ProgressResult{}, invalid("user data needs a user")
	}
	if positionMs < 0 || durationMs < 0 {
		return ProgressResult{}, invalid("position and duration must not be negative")
	}
	it, err := s.loadSummary(ctx, a, itemID)
	if err != nil {
		return ProgressResult{}, err
	}
	if isContainer(it.Kind) {
		return ProgressResult{}, invalid("progress applies to playable items only")
	}
	if durationMs == 0 && it.RuntimeMs != nil {
		durationMs = *it.RuntimeMs
	}
	switch {
	case durationMs > 0 && positionMs > durationMs:
		positionMs = durationMs
	case durationMs == 0 && positionMs > MaxUnknownDurationPositionMs:
		return ProgressResult{}, invalid("position_ms is beyond 48 hours for an item of unknown duration")
	}
	now := s.nowMs()
	eff := effectiveTime(at, now)
	var res ProgressResult
	err = s.tx(ctx, func(q *librarydb.Queries, tx *sql.Tx) error {
		cur, err := q.GetUserDataProgress(ctx, librarydb.GetUserDataProgressParams{UserID: a.UserID, ItemID: itemID})
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("library: read progress: %w", err)
		}
		if at != nil && older(eff, cur.ProgressAt) {
			res.Skipped = true
			return nil
		}
		next := librarydb.UpsertProgressParams{
			UserID: a.UserID, ItemID: itemID, Played: cur.Played, PlayCount: cur.PlayCount,
			PositionMs: positionMs, At: sql.NullInt64{Int64: eff, Valid: true}, Now: now,
		}
		switch progressZone(positionMs, durationMs) {
		case zoneEnd:
			next.Played, next.PositionMs = 1, 0
			res.Finished = true
			if countPlay {
				next.PlayCount++
				res.Counted = true
			}
		case zoneStart:
			if cur.PositionMs == 0 {
				next.PositionMs = 0
			}
		}
		if err := q.UpsertProgress(ctx, next); err != nil {
			// A user deleted, or an item removed, since the checks
			// above fails the foreign key: not found, not a failure.
			return dbErr("write progress", err)
		}
		if within != nil {
			return within(tx, res)
		}
		return nil
	})
	if err != nil {
		return ProgressResult{}, err
	}
	if res.UserData, err = s.userData(ctx, a, itemID); err != nil {
		return ProgressResult{}, err
	}
	return res, nil
}

type zone int

const (
	zoneMiddle zone = iota
	zoneStart
	zoneEnd
)

// progressZone classifies a position; the end zone wins over the start
// zone for very short items.
func progressZone(positionMs, durationMs int64) zone {
	if durationMs > 0 && positionMs*100 >= durationMs*progressDonePercent {
		return zoneEnd
	}
	if positionMs < progressStartMinMs || positionMs*100 < durationMs*progressStartPercent {
		return zoneStart
	}
	return zoneMiddle
}
