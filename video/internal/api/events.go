package api

import (
	"context"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/events"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback"
)

// hookTimeout bounds work a hook starts in the background.
const hookTimeout = 30 * time.Second

// wireEvents connects the services' hooks to the event hub and to each
// other. Payloads are the spec's event schemas, so the stream carries
// exactly what the Swift client decodes.
func (s *Server) wireEvents() {
	hub := s.d.Events
	s.d.Access.OnChange(s.d.Playback.OnAccessChange)
	s.d.Access.OnChange(func(_ context.Context, c access.Change) {
		ev := apigen.EventAccessChanged{Revision: c.Revision}
		var err error
		if c.Everyone {
			err = hub.PublishAll(events.TypeAccessChanged, ev)
		} else {
			err = hub.PublishTo(c.UserIDs, events.TypeAccessChanged, ev)
		}
		if err != nil {
			s.log.Warn("api: publish access change", "error", err)
		}
	})
	// Play sessions of an auth session end inside the transaction that
	// deletes it, so no play session outlives its auth session even for a
	// moment; their worker jobs are deleted in the background after the
	// commit. The device's stream gets session.revoked and closes then.
	s.d.Auth.BeforeSessionsEnd(s.d.Playback.EndAuthSessions)
	s.d.Auth.OnSessionRevoked(func(sessionID, _ string) {
		hub.CloseSession(sessionID)
	})
	s.d.Playback.OnPlayback(func(e playback.PlaybackEvent) {
		s.publish(e.UserID, e.Type, apigen.EventPlayback{
			PlaySessionID: e.PlaySessionID, DeviceID: e.DeviceID, ItemID: e.ItemID,
			PositionMs: e.PositionMs, State: apigen.PlaybackState(e.State),
		})
	})
	s.d.Playback.OnUserDataChanged(func(e playback.UserDataEvent) {
		s.publishUserData(e.UserID, e.ItemID, e.UserData)
	})
	s.d.Playback.OnDownloadChanged(func(e playback.DownloadEvent) {
		s.publish(e.UserID, events.TypeDownloadChanged, apigen.EventDownloadChanged{
			DownloadID: e.DownloadID, DeviceID: e.DeviceID, State: apigen.DownloadState(e.State),
		})
	})
	s.d.Library.OnScanFinished(func(sc scan.Scan) {
		if !sc.Changed() {
			return
		}
		ctx, cancel := context.WithTimeout(s.bg, hookTimeout)
		defer cancel()
		rev, err := s.d.Access.Revision(ctx)
		if err != nil {
			s.log.Warn("api: list users of a changed library", "library_id", sc.LibraryID, "error", err)
			return
		}
		var users []string
		for _, id := range hub.Users() {
			a, err := s.d.Access.For(ctx, id, rev)
			if err != nil {
				s.log.Warn("api: check library audience", "error", err)
				continue
			}
			if a.Can(access.View, access.Ref{LibraryID: sc.LibraryID}) {
				users = append(users, id)
			}
		}
		if len(users) == 0 {
			return
		}
		if err := hub.PublishTo(users, events.TypeLibraryChanged, apigen.EventLibraryChanged{LibraryID: sc.LibraryID}); err != nil {
			s.log.Warn("api: publish event", "type", events.TypeLibraryChanged, "error", err)
		}
	})
}

func (s *Server) publish(userID, typ string, payload any) {
	if err := s.d.Events.Publish(userID, typ, payload); err != nil {
		s.log.Warn("api: publish event", "type", typ, "error", err)
	}
}

func (s *Server) publishUserData(userID, itemID string, ud library.UserData) {
	s.publish(userID, events.TypeUserDataChanged, apigen.EventUserDataChanged{
		ItemID: itemID, Played: ud.Played, PlayCount: int32(ud.PlayCount), Favourite: ud.Favourite,
		PositionMs: ud.PositionMs, LastPlayedAt: ud.LastPlayedAt,
	})
}
