package scan

import (
	"strings"

	scanfw "github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/metadata"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/naming"
)

// maxVideoGenres caps the genres a video gets from its categories and tags.
const maxVideoGenres = 10

// ClassifyYouTube plans the channels of one library folder.
//
// Every top-level folder is a channel (named, and identified when the name
// carries a "[UC…]" id or a channel-level .info.json does). Every video
// anywhere below it is one of its videos; subfolders such as years only
// group. A video's .info.json gives its title, description, upload date,
// ids, categories and tags; without one the yt-dlp file name is used.
//
// Identity: a channel is keyed by its folder; a video by its channel's key
// and its YouTube id when known (so it survives moves between the channel's
// subfolders), else by its path inside the channel folder without
// extension. The same id in two channels is two videos.
func ClassifyYouTube(root *scanfw.Dir, sc scanfw.Sidecars, rep scanfw.Reporter) []*Item {
	for _, f := range root.Of(classVideo) {
		rep.Warn(CodeLooseFile, f.Rel, "video in the root of a YouTube library; put it in a channel folder")
	}
	var out []*Item
	for _, d := range root.Dirs {
		if it := classifyChannel(d, sc, rep); it != nil {
			out = append(out, it)
		}
	}
	return out
}

func classifyChannel(d *scanfw.Dir, sc scanfw.Sidecars, rep scanfw.Reporter) *Item {
	cf := naming.ParseChannelFolder(d.Name)
	ch := &Item{Kind: library.ItemChannel, Key: "c:" + keyPath(d.Rel)}
	channelID := cf.ChannelID

	videoBases := map[string]bool{}
	for _, f := range d.Of(classVideo) {
		videoBases[lowerName(fileBase(f))] = true
	}
	var infoBase string
	for _, f := range d.Of(classInfoJSON) {
		if videoBases[lowerName(fileBase(f))] {
			continue
		}
		ij, ok := readInfoJSON(sc, f, rep)
		if !ok || ij.Kind != metadata.InfoPlaylist {
			continue
		}
		p := ij.Playlist
		ch.Meta.Title = firstNonEmpty(p.Channel, p.Uploader)
		ch.Meta.Overview = p.Description
		if channelID == "" {
			channelID = p.ChannelID
		}
		infoBase = fileBase(f)
		break
	}
	if strings.TrimSpace(ch.Meta.Title) == "" {
		ch.Meta.Title = strings.TrimSpace(cf.Name)
	}
	if ch.Meta.Title == "" {
		ch.Meta.Title = firstNonEmpty(strings.TrimSpace(d.Name), "Untitled")
	}
	ch.NameOnly = infoBase == ""
	if channelID != "" {
		ch.Meta.ExternalIDs = map[string]string{metadata.IDYouTube: channelID}
	}
	for _, img := range d.Of(classImage) {
		for _, b := range []string{d.Name, infoBase} {
			if b == "" {
				continue
			}
			if a, ok := naming.ParseArtwork(b, img.Name); ok && a.ForBase != "" {
				kind := artKind(a.Kind)
				if a.Kind == naming.ArtThumb {
					kind = string(naming.ArtPoster) // "<channel>.jpg" is the avatar
				}
				ch.addArt(kind, img)
			}
		}
	}
	for _, img := range d.Of(classImage) {
		if a, ok := naming.ParseArtwork("", img.Name); ok && a.ForBase == "" && a.Season == nil {
			ch.addArt(artKind(a.Kind), img)
		}
	}

	byKey := map[string]*Item{}
	var walk func(vd *scanfw.Dir)
	walk = func(vd *scanfw.Dir) {
		videos := vd.Of(classVideo)
		for _, f := range videos {
			v := classifyVideo(ch.Key, d, vd, f, videos, sc, rep)
			if have := byKey[v.Key]; have != nil {
				have.Files = append(have.Files, v.Files...)
				continue
			}
			byKey[v.Key] = v
			ch.Children = append(ch.Children, v)
		}
		for _, sub := range vd.Dirs {
			walk(sub)
		}
	}
	walk(d)
	if len(ch.Children) == 0 {
		return nil
	}
	for _, v := range ch.Children {
		distinctVersions(v.Files)
	}
	return ch
}

func classifyVideo(chKey string, chDir, d *scanfw.Dir, f *scanfw.File, siblings []*scanfw.File, sc scanfw.Sidecars, rep scanfw.Reporter) *Item {
	yv := naming.ParseYouTubeVideo(f.Name)
	it := &Item{Kind: library.ItemVideo, NameOnly: true}
	var studio string
	foreign := false
	if jf := findFile(d, classInfoJSON, lowerName(fileBase(f)+".info.json")); jf != nil {
		if ij, ok := readInfoJSON(sc, jf, rep); ok {
			if ij.Kind == metadata.InfoVideo {
				v := ij.Video
				m := v.Item()
				m.Genres = capList(append(append([]string(nil), v.Categories...), v.Tags...), maxVideoGenres)
				m.RuntimeMS = 0 // the probe is the authority on duration
				applyMeta(it, m)
				if v.ID != "" {
					// The info.json id wins over the name; ids of other
					// extractors give identity but no youtube external id.
					yv.VideoID, foreign = v.ID, !v.IsYouTube()
				}
				studio = firstNonEmpty(v.Channel, v.Uploader)
				it.NameOnly = m.Title == ""
			} else {
				rep.Warn(CodeInfoJSONInvalid, jf.Rel, "expected a video info.json, found a %s", ij.Kind)
			}
		}
	}
	m := metadata.Item{Title: yv.Title, Premiered: yv.UploadDate}
	if len(yv.UploadDate) >= 4 {
		m.Year = atoiSafe(yv.UploadDate[:4])
	}
	if yv.VideoID != "" && !foreign && looksLikeYouTubeID(yv.VideoID) {
		m.IDs = map[string]string{metadata.IDYouTube: yv.VideoID}
	}
	if strings.TrimSpace(m.Title) == "" {
		m.Title = fileTitle(f)
	}
	applyMeta(it, m)
	if studio != "" {
		it.Studios = []string{studio}
	}
	if yv.VideoID != "" {
		it.Key = chKey + "/v:" + yv.VideoID
	} else {
		rel := strings.TrimPrefix(f.Rel, chDir.Rel+"/")
		it.Key = chKey + "/vf:" + keyPath(strings.TrimSuffix(rel, "."+extOf(f.Name)))
	}
	it.Files = []*PlannedFile{{Original: scanfw.Original{File: f}, Subtitles: subtitlesFor(f, siblings, withSubs(d)...)}}
	for _, img := range d.Of(classImage) {
		a, ok := naming.ParseArtwork(fileBase(f), img.Name)
		if !ok || a.ForBase == "" {
			continue
		}
		it.addArt(artKind(a.Kind), img)
		if a.Kind == naming.ArtThumb {
			it.addArt(string(naming.ArtPoster), img) // fallback: the thumbnail
		}
	}
	return it
}

func extOf(name string) string {
	_, e := naming.SplitExt(name)
	return e
}

func atoiSafe(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0
		}
		n = n*10 + int(s[i]-'0')
	}
	return n
}

func looksLikeYouTubeID(s string) bool {
	if len(s) != 11 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// capList de-duplicates case-insensitively and keeps at most n entries.
func capList(l []string, n int) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range l {
		k := strings.ToLower(strings.TrimSpace(s))
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, strings.TrimSpace(s))
		if len(out) == n {
			break
		}
	}
	return out
}
