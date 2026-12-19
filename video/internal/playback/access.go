package playback

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback/playbackdb"
)

// A signed request carries its snapshot through the media methods. Internal
// callers that reloaded a session from storage need a fresh one.
func (s *Service) sessionScope(ctx context.Context, sess Session) (access.Set, error) {
	if sess.scope.UserID != "" {
		return sess.scope, nil
	}
	return s.access.For(ctx, sess.UserID, 0)
}

func (s *Service) checkItem(ctx context.Context, a access.Set, id string, action access.Action) error {
	r, err := s.q.ItemAccessRef(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	ref := access.Ref{LibraryID: r.LibraryID, TitleID: r.TitleID}
	if !a.Can(access.View, ref) {
		return ErrNotFound
	}
	if !a.Can(action, ref) {
		return ErrDownloadsNotPermitted
	}
	return nil
}

// OnAccessChange handles committed changes even if the client disconnects.
// Expiry and inserts racing this hook are caught by the sweeps. Signed
// requests always check independently of both.
func (s *Service) OnAccessChange(ctx context.Context, c access.Change) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if _, err := s.cleanAccess(ctx, c, true, true); err != nil {
		s.log.WarnContext(ctx, "playback: clean up after access change", "error", err)
	}
}

func (s *Service) cleanAccess(ctx context.Context, c access.Change, sessions, downloads bool) (int, error) {
	if c.Revision == 0 {
		rev, err := s.access.Revision(ctx)
		if err != nil {
			return 0, err
		}
		c.Revision = rev
	}
	sets := map[string]access.Set{}
	lost := func(user, lib, title string, action access.Action) (bool, error) {
		if !c.Everyone && !slices.Contains(c.UserIDs, user) {
			return false, nil
		}
		a, ok := sets[user]
		if !ok {
			var err error
			a, err = s.access.For(ctx, user, c.Revision)
			if err != nil {
				return false, err
			}
			sets[user] = a
		}
		return !a.Can(action, access.Ref{LibraryID: lib, TitleID: title}), nil
	}
	n := 0
	if sessions {
		rows, err := s.q.ListLiveSessionRefs(ctx, c.LibraryID)
		if err != nil {
			return n, err
		}
		for _, r := range rows {
			denied, err := lost(r.UserID, r.LibraryID, r.TitleID, access.View)
			if err != nil {
				return n, err
			}
			if !denied {
				continue
			}
			var ended playbackdb.EndHiddenSessionRow
			err = s.tx(ctx, func(q *playbackdb.Queries) error {
				var err error
				ended, err = q.EndHiddenSession(ctx, playbackdb.EndHiddenSessionParams{ID: r.ID, Now: nullMs(s.now().UnixMilli())})
				return err
			})
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return n, err
			}
			s.finishEnded([]endedSession{endedFromRow(ended.ID, ended.UserID, ended.DeviceID, ended.ItemID, ended.PositionMs, ended.Plan, StateEnded)})
			n++
		}
	}
	if downloads {
		rows, err := s.q.ListLiveDownloadRefs(ctx, c.LibraryID)
		if err != nil {
			return n, err
		}
		for _, r := range rows {
			denied, err := lost(r.UserID, r.LibraryID, r.TitleID, access.Download)
			if err != nil {
				return n, err
			}
			if !denied {
				continue
			}
			if err := s.revokeDownload(ctx, r.ID, RevokedAccessRemoved); err != nil {
				return n, err
			}
			n++
		}
	}
	return n, nil
}
