package api

// Mapping between domain types (auth, library, worker) and API models. No
// business logic here: shapes and units only.

import (
	"encoding/json"
	"strconv"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	"github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search/feed"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

func optStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func optI32(p *int) *int32 {
	if p == nil {
		return nil
	}
	v := int32(*p)
	return &v
}

func optPosI32(n int) *int32 {
	if n <= 0 {
		return nil
	}
	v := int32(n)
	return &v
}

func optPosI64(n int64) *int64 {
	if n <= 0 {
		return nil
	}
	return &n
}

func optInt(p *int32) *int {
	if p == nil {
		return nil
	}
	v := int(*p)
	return &v
}

func toAdminUser(u auth.User, libraryIDs []string, ids []auth.Identity) apigen.AdminUser {
	if libraryIDs == nil {
		libraryIDs = []string{}
	}
	out := apigen.AdminUser{
		ID: u.ID, DisplayName: u.DisplayName, Email: optStr(u.Email), IsAdmin: u.IsAdmin,
		AllLibraries: u.AllLibraries, Disabled: u.Disabled, LibraryIds: libraryIDs, MayDownload: u.MayDownload,
		Identities: make([]apigen.OIDCIdentity, len(ids)), CreatedAt: u.CreatedAt, UpdatedAt: u.UpdatedAt,
	}
	for i, id := range ids {
		out.Identities[i] = apigen.OIDCIdentity{Issuer: id.Issuer, Subject: id.Subject}
	}
	return out
}

func toDevice(d auth.Device, currentDeviceID string) apigen.Device {
	out := apigen.Device{
		ID: d.ID, Name: d.Name, Platform: apigen.DevicePlatform(d.Platform), AppVersion: d.AppVersion,
		CreatedAt: d.CreatedAt, LastSeenAt: d.LastSeenAt, LastIP: optStr(d.LastIP), Current: d.ID == currentDeviceID,
		SignedIn: d.SignedIn,
	}
	if d.SignInMethod != "" {
		m := apigen.SignInMethod(d.SignInMethod)
		out.SignInMethod = &m
	}
	return out
}

func toLibrary(l library.Library) apigen.Library {
	return apigen.Library{CanDownload: &l.CanDownload, ID: l.ID, Name: l.Name, Kind: apigen.LibraryKind(l.Kind), CreatedAt: l.CreatedAt, UpdatedAt: l.UpdatedAt}
}

func toAdminLibrary(l library.Library) apigen.AdminLibrary {
	out := apigen.AdminLibrary{
		ID: l.ID, Name: l.Name, Kind: apigen.LibraryKind(l.Kind), CreatedAt: l.CreatedAt, UpdatedAt: l.UpdatedAt,
		OwnerID: l.OwnerID, OwnerName: l.OwnerName,
		Folders: make([]apigen.LibraryFolder, len(l.Folders)),
	}
	for i, f := range l.Folders {
		out.Folders[i] = apigen.LibraryFolder{ID: f.ID, Root: f.Root, Path: f.Path}
	}
	return out
}

func fromFolders(in []apigen.LibraryFolderInput) []library.Folder {
	out := make([]library.Folder, len(in))
	for i, f := range in {
		out[i] = library.Folder{Root: f.Root, Path: f.Path}
	}
	return out
}

func toArtworkRef(a *library.ArtworkRef) *apigen.ArtworkRef {
	if a == nil {
		return nil
	}
	return &apigen.ArtworkRef{ID: a.ID, Etag: a.ETag, Width: int32(a.Width), Height: int32(a.Height)}
}

func toItemArtwork(a library.ItemArtwork) apigen.ItemArtwork {
	return apigen.ItemArtwork{
		Poster: toArtworkRef(a.Poster), Backdrop: toArtworkRef(a.Backdrop),
		Thumb: toArtworkRef(a.Thumb), Logo: toArtworkRef(a.Logo),
	}
}

func toUserData(u library.UserData) apigen.UserData {
	return apigen.UserData{
		Played: u.Played, PlayCount: int32(u.PlayCount), Favourite: u.Favourite,
		PositionMs: u.PositionMs, LastPlayedAt: u.LastPlayedAt,
	}
}

func isContainer(kind string) bool {
	return kind == library.ItemSeries || kind == library.ItemSeason || kind == library.ItemChannel
}

func toSummary(it library.ItemSummary) apigen.ItemSummary {
	out := apigen.ItemSummary{CanDownload: it.CanDownload,
		ID: it.ID, LibraryID: it.LibraryID, Kind: apigen.ItemKind(it.Kind), Title: it.Title, SortTitle: it.SortTitle,
		Year: optI32(it.Year), Premiered: optStr(it.Premiered), RuntimeMs: it.RuntimeMs,
		OfficialRating: optStr(it.OfficialRating), CommunityRating: it.CommunityRating,
		ParentID: optStr(it.ParentID), SeriesID: optStr(it.SeriesID), SeriesTitle: optStr(it.SeriesTitle),
		SeasonNumber: optI32(it.SeasonNumber), IndexNumber: optI32(it.IndexNumber), IndexNumberEnd: optI32(it.IndexNumberEnd),
		ChildCount: int32(it.ChildCount), AddedAt: it.AddedAt,
		Artwork: toItemArtwork(it.Artwork), UserData: toUserData(it.UserData),
	}
	if it.ExtraKind != "" {
		k := apigen.ExtraKind(it.ExtraKind)
		out.ExtraKind = &k
	}
	if isContainer(it.Kind) {
		n := int32(it.UserData.UnplayedCount)
		out.UnplayedCount = &n
	}
	return out
}

func toSummaries(items []library.ItemSummary) []apigen.ItemSummary {
	out := make([]apigen.ItemSummary, len(items))
	for i, it := range items {
		out[i] = toSummary(it)
	}
	return out
}

func toItemPage(p library.ItemsPage) apigen.ItemPage {
	return apigen.ItemPage{Items: toSummaries(p.Items), NextCursor: optStr(p.NextCursor)}
}

func toNamedRefs(in []library.NamedRef) []apigen.NamedRef {
	out := make([]apigen.NamedRef, len(in))
	for i, n := range in {
		out[i] = apigen.NamedRef{ID: n.ID, Name: n.Name}
	}
	return out
}

func toDetail(d library.ItemDetail) apigen.ItemDetail {
	s := toSummary(d.ItemSummary)
	out := apigen.ItemDetail{CanDownload: &s.CanDownload,
		ID: s.ID, LibraryID: s.LibraryID, Kind: s.Kind, Title: s.Title, SortTitle: s.SortTitle, Year: s.Year,
		Premiered: s.Premiered, RuntimeMs: s.RuntimeMs, OfficialRating: s.OfficialRating,
		CommunityRating: s.CommunityRating, ParentID: s.ParentID, SeriesID: s.SeriesID, SeriesTitle: s.SeriesTitle,
		SeasonNumber: s.SeasonNumber, IndexNumber: s.IndexNumber, IndexNumberEnd: s.IndexNumberEnd,
		ExtraKind: s.ExtraKind, ChildCount: s.ChildCount, UnplayedCount: s.UnplayedCount, AddedAt: s.AddedAt,
		Artwork: s.Artwork, UserData: s.UserData,
		OriginalTitle: optStr(d.OriginalTitle), Overview: optStr(d.Overview), Tagline: optStr(d.Tagline), Ended: optStr(d.Ended),
		Genres: toNamedRefs(d.Genres), Studios: toNamedRefs(d.Studios),
		People:            make([]apigen.Credit, len(d.People)),
		ExternalIds:       apigen.ExternalIds(d.ExternalIDs),
		Versions:          make([]apigen.MediaVersion, 0, len(d.Versions)),
		Extras:            toSummaries(d.Extras),
		PreviousEpisodeID: optStr(d.PreviousID), NextEpisodeID: optStr(d.NextID),
	}
	if out.ExternalIds == nil {
		out.ExternalIds = apigen.ExternalIds{}
	}
	for i, c := range d.People {
		out.People[i] = apigen.Credit{
			PersonID: c.PersonID, Name: c.Name, Role: apigen.CreditRole(c.Role),
			Character: optStr(c.Character), Photo: toArtworkRef(c.Photo),
		}
	}
	for _, v := range d.Versions {
		if len(v.Parts) > 0 {
			out.Versions = append(out.Versions, toVersion(v))
		}
	}
	if d.Kind == library.ItemSeries {
		seasons := toSummaries(d.Seasons)
		out.Seasons = &seasons
	}
	if d.Series != nil {
		out.Series = &apigen.ItemRef{ID: d.Series.ID, Kind: apigen.ItemKind(library.ItemSeries), Title: d.Series.Title}
	}
	if d.Season != nil {
		out.Season = &apigen.ItemRef{ID: d.Season.ID, Kind: apigen.ItemKind(library.ItemSeason), Title: d.Season.Title, IndexNumber: s.SeasonNumber}
	}
	return out
}

// textSubtitleFormats are external subtitle formats that can be converted.
var textSubtitleFormats = map[string]bool{"srt": true, "subrip": true, "ass": true, "ssa": true, "vtt": true, "webvtt": true, "ttml": true, "smi": true}

// decodeProbe reads a stored worker.ProbeResult. Missing or unreadable
// probe data (a file not yet probed, or stored by an older worker) yields
// nil: the version is listed without stream details rather than failing.
func decodeProbe(raw json.RawMessage) *worker.ProbeResult {
	if len(raw) == 0 {
		return nil
	}
	var p worker.ProbeResult
	if json.Unmarshal(raw, &p) != nil {
		return nil
	}
	return &p
}

var videoRanges = map[string]bool{"sdr": true, "hdr10": true, "hdr10plus": true, "hlg": true, "dolby_vision": true}

func toVersion(v library.Version) apigen.MediaVersion {
	first := v.Parts[0]
	out := apigen.MediaVersion{
		ID: first.MediaFileID, Name: v.Name, Container: optStr(first.Container), BitRate: first.BitRate,
		Parts:           make([]apigen.MediaPart, len(v.Parts)),
		VideoStreams:    []apigen.VideoStream{},
		AudioStreams:    []apigen.AudioStream{},
		SubtitleStreams: []apigen.SubtitleStream{},
	}
	var total int64
	allDur := true
	for i, p := range v.Parts {
		out.Size += p.Size
		out.Missing = out.Missing || p.Missing
		if p.DurationMs != nil {
			total += *p.DurationMs
		} else {
			allDur = false
		}
		out.Parts[i] = apigen.MediaPart{
			ID: p.MediaFileID, Index: int32(p.PartIndex), Container: optStr(p.Container),
			DurationMs: p.DurationMs, BitRate: p.BitRate, Size: p.Size,
		}
	}
	if allDur {
		out.DurationMs = &total
	}
	if pr := decodeProbe(first.Probe); pr != nil {
		for _, vs := range pr.Video {
			s := apigen.VideoStream{
				Index: int32(vs.Index), Codec: vs.Codec, Profile: optStr(vs.Profile), Level: optPosI32(vs.Level),
				Width: int32(vs.Width), Height: int32(vs.Height), BitRate: optPosI64(vs.BitRate),
				BitDepth: optPosI32(vs.BitDepth), Default: vs.Default,
			}
			if vs.FrameRate > 0 {
				fr := vs.FrameRate
				s.FrameRate = &fr
			}
			if videoRanges[vs.HDR] {
				r := apigen.VideoRange(vs.HDR)
				s.VideoRange = &r
			}
			out.VideoStreams = append(out.VideoStreams, s)
		}
		for _, as := range pr.Audio {
			out.AudioStreams = append(out.AudioStreams, apigen.AudioStream{
				Index: int32(as.Index), Codec: as.Codec, Profile: optStr(as.Profile), Language: optStr(as.Language),
				Title: optStr(as.Title), Channels: int32(as.Channels), ChannelLayout: optStr(as.ChannelLayout),
				SampleRate: optPosI32(as.SampleRate), BitRate: optPosI64(as.BitRate), Default: as.Default,
			})
		}
		for _, ss := range pr.Subtitles {
			idx := int32(ss.Index)
			out.SubtitleStreams = append(out.SubtitleStreams, apigen.SubtitleStream{
				ID: first.MediaFileID + ":" + strconv.Itoa(ss.Index), Source: apigen.SubtitleSource("embedded"),
				Index: &idx, Codec: ss.Codec, Language: optStr(ss.Language), Title: optStr(ss.Title),
				Forced: ss.Forced, SDH: ss.SDH, Default: ss.Default, Text: ss.Text,
			})
		}
	}
	for _, sub := range first.Subtitles {
		out.SubtitleStreams = append(out.SubtitleStreams, apigen.SubtitleStream{
			ID: sub.ID, Source: apigen.SubtitleSource("external"), Codec: sub.Format,
			Language: optStr(sub.Language), Title: optStr(sub.Title),
			Forced: sub.Forced, SDH: sub.SDH, Default: sub.Default, Text: textSubtitleFormats[sub.Format],
		})
	}
	return out
}

func toPerson(p library.Person) apigen.Person {
	return apigen.Person{ID: p.ID, Name: p.Name, SortName: p.SortName, Photo: toArtworkRef(p.Photo)}
}

func toPeople(in []library.Person) []apigen.Person {
	out := make([]apigen.Person, len(in))
	for i, p := range in {
		out[i] = toPerson(p)
	}
	return out
}

func toHome(h library.Home) apigen.Home {
	out := apigen.Home{
		ContinueWatching: toSummaries(h.ContinueWatching), NextUp: toSummaries(h.NextUp),
		Favourites: toSummaries(h.Favourites), Latest: make([]apigen.HomeLatestRow, len(h.Latest)),
	}
	for i, l := range h.Latest {
		out.Latest[i] = apigen.HomeLatestRow{
			Library: apigen.LibraryRef{ID: l.LibraryID, Name: l.LibraryName, Kind: apigen.LibraryKind(l.LibraryKind)},
			Items:   toSummaries(l.Items),
		}
	}
	return out
}

func toScan(sc scan.Scan, counts *apigen.ScanEntryCounts) apigen.Scan {
	return apigen.Scan{
		ID: sc.ID, LibraryID: sc.LibraryID, State: apigen.ScanState(sc.State), Trigger: apigen.ScanTrigger(sc.Trigger), StartedAt: sc.StartedAt, FinishedAt: sc.FinishedAt,
		FilesSeen: sc.FilesSeen, FilesAdded: sc.FilesAdded, FilesChanged: sc.FilesChanged, FilesRemoved: sc.FilesRemoved,
		ItemsAdded: sc.ItemsAdded, ItemsRemoved: sc.ItemsRemoved, EntryCounts: counts, Error: optStr(sc.Error), CreatedAt: sc.CreatedAt,
	}
}

func toScanEntry(e scan.Entry) apigen.ScanEntry {
	return apigen.ScanEntry{ID: e.ID, Severity: apigen.ScanEntrySeverity(e.Severity), Code: e.Code, RelPath: e.RelPath, Message: e.Message}
}

func toItemCounts(m map[string]int64) apigen.ItemCounts {
	return apigen.ItemCounts{
		Movie: m[library.ItemMovie], Series: m[library.ItemSeries], Season: m[library.ItemSeason],
		Episode: m[library.ItemEpisode], Video: m[library.ItemVideo], Channel: m[library.ItemChannel], Extra: m[library.ItemExtra],
	}
}

// toSearchIndexStatus maps a feeder's status; times are unix milliseconds,
// absent while they have not happened.
func toSearchIndexStatus(name string, st feed.Status) apigen.SearchIndexStatus {
	out := apigen.SearchIndexStatus{
		Index: name, State: apigen.SearchIndexStateBuilding, Ready: st.Ready,
		Documents: int64(st.Documents), Bytes: st.Bytes,
		AppliedSeq: st.AppliedSeq, NewestSeq: st.NewestSeq, Lag: st.Lag, Gaps: int32(st.Gaps),
		BuildDurationMs: st.BuildDuration.Milliseconds(),
	}
	if st.State == "ready" {
		out.State = apigen.SearchIndexStateReady
	}
	if !st.BuiltAt.IsZero() {
		out.BuiltAt = optPosI64(st.BuiltAt.UnixMilli())
	}
	if st.LastError != "" {
		out.LastError = &st.LastError
		if !st.LastErrorAt.IsZero() {
			out.LastErrorAt = optPosI64(st.LastErrorAt.UnixMilli())
		}
	}
	return out
}
