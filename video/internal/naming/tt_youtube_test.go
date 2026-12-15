package naming

import (
	"strings"
	"testing"
)

type yrow struct {
	in, title, date, id string
	bug                 string
}

func yt(in, title, date, id string, bug ...string) yrow {
	r := yrow{in: in, title: title, date: date, id: id}
	if len(bug) > 0 {
		r.bug = bug[0]
	}
	return r
}

var videoIDs = []string{
	"dQw4w9WgXcQ", "-AbCdEfGh1j", "_AbCdEfGh1j", "aBcDeFgHiJk", "9bZkp7q19f0", "kJQP7kiw5Fk",
	"jNQXAC9IVRw", "0123456789a", "a-b_c-d_e-f", "Zz--__Zz--_", "AAAAAAAAAAA", "dQwFgXcQhJk",
	"-----------", "___________", "1234567890-",
}

func genYouTubeRows() []yrow {
	var rows []yrow
	for _, id := range videoIDs {
		if strings.Trim(id, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") == "" {
			// decision: an all-caps bracket is a tag, not an id.
			rows = append(rows,
				yt("My Video Title ["+id+"].mkv", "My Video Title ["+id+"]", "", ""),
				yt("20230115 - My Video Title ["+id+"].mp4", "My Video Title ["+id+"]", "2023-01-15", ""),
				yt("2023-01-15 - My Video Title ("+id+").webm", "My Video Title ("+id+")", "2023-01-15", ""),
				yt("NA - My Video Title ["+id+"].mkv", "My Video Title ["+id+"]", "", ""),
				yt("2023.01.15 My Video Title ["+id+"].mkv", "My Video Title ["+id+"]", "2023-01-15", ""),
				yt("Channel/2023/20230115 - My Video Title ["+id+"].mkv", "My Video Title ["+id+"]", "2023-01-15", ""),
				yt("My Video Title ["+id+"].info.json", "My Video Title ["+id+"]", "", ""),
			)
			continue
		}
		rows = append(rows,
			yt("My Video Title ["+id+"].mkv", "My Video Title", "", id),
			yt("20230115 - My Video Title ["+id+"].mp4", "My Video Title", "2023-01-15", id),
			yt("2023-01-15 - My Video Title ("+id+").webm", "My Video Title", "2023-01-15", id),
			yt("NA - My Video Title ["+id+"].mkv", "My Video Title", "", id),
			yt("2023.01.15 My Video Title ["+id+"].mkv", "My Video Title", "2023-01-15", id),
			yt("Channel/2023/20230115 - My Video Title ["+id+"].mkv", "My Video Title", "2023-01-15", id),
			yt("My Video Title ["+id+"].info.json", "My Video Title", "", id),
		)
	}
	return rows
}

var plainYouTube = []yrow{
	yt("Title [dQw4w9WgXcQ].mkv", "Title", "", "dQw4w9WgXcQ"),
	yt("Title [dQw4w9WgXcQ].MP4", "Title", "", "dQw4w9WgXcQ"),
	yt("Title  [dQw4w9WgXcQ].mkv", "Title", "", "dQw4w9WgXcQ"),
	yt("Title[dQw4w9WgXcQ].mkv", "Title", "", "dQw4w9WgXcQ"),
	yt("Title - [dQw4w9WgXcQ].mkv", "Title", "", "dQw4w9WgXcQ"),
	yt("[dQw4w9WgXcQ].mkv", "dQw4w9WgXcQ", "", "dQw4w9WgXcQ"),
	yt("20230115 [dQw4w9WgXcQ].mkv", "dQw4w9WgXcQ", "2023-01-15", "dQw4w9WgXcQ"),
	yt("20230115 - Title [dQw4w9WgXcQ].mkv", "Title", "2023-01-15", "dQw4w9WgXcQ"),
	yt("20230115 Title [dQw4w9WgXcQ].mkv", "Title", "2023-01-15", "dQw4w9WgXcQ"),
	yt("20230115_Title [dQw4w9WgXcQ].mkv", "Title", "2023-01-15", "dQw4w9WgXcQ"),
	yt("2023-01-15 - Title [dQw4w9WgXcQ].mkv", "Title", "2023-01-15", "dQw4w9WgXcQ"),
	yt("2023-01-15_Title_[dQw4w9WgXcQ].mkv", "Title", "2023-01-15", "dQw4w9WgXcQ"),
	yt("2023.01.15 - Title [dQw4w9WgXcQ].mkv", "Title", "2023-01-15", "dQw4w9WgXcQ"),
	yt("2023_01_15 - Title [dQw4w9WgXcQ].mkv", "Title", "2023-01-15", "dQw4w9WgXcQ"),
	yt("[2023-01-15] Title [dQw4w9WgXcQ].mkv", "Title", "2023-01-15", "dQw4w9WgXcQ"),
	yt("(2023-01-15) Title [dQw4w9WgXcQ].mkv", "Title", "2023-01-15", "dQw4w9WgXcQ"),
	yt("2023-01-15.Title.[dQw4w9WgXcQ].mkv", "Title", "2023-01-15", "dQw4w9WgXcQ"),
	yt("20231301 - Title [dQw4w9WgXcQ].mkv", "20231301 - Title", "", "dQw4w9WgXcQ"),
	yt("20230230 - Title [dQw4w9WgXcQ].mkv", "20230230 - Title", "", "dQw4w9WgXcQ"),
	yt("20230115Title [dQw4w9WgXcQ].mkv", "20230115Title", "", "dQw4w9WgXcQ"),
	yt("2023-01-15Title [dQw4w9WgXcQ].mkv", "2023-01-15Title", "", "dQw4w9WgXcQ"),
	yt("18990115 - Title [dQw4w9WgXcQ].mkv", "18990115 - Title", "", "dQw4w9WgXcQ"),
	yt("2023 Recap [dQw4w9WgXcQ].mkv", "2023 Recap", "", "dQw4w9WgXcQ"),
	yt("100 Days of Code [dQw4w9WgXcQ].mkv", "100 Days of Code", "", "dQw4w9WgXcQ"),
	yt("Top 10 of 2023 [dQw4w9WgXcQ].mkv", "Top 10 of 2023", "", "dQw4w9WgXcQ"),
	yt("01 - Intro [dQw4w9WgXcQ].mkv", "01 - Intro", "", "dQw4w9WgXcQ"),
	yt("NA - Title [dQw4w9WgXcQ].mkv", "Title", "", "dQw4w9WgXcQ"),
	yt("NA_Title [dQw4w9WgXcQ].mkv", "Title", "", "dQw4w9WgXcQ"),
	yt("NA Title [dQw4w9WgXcQ].mkv", "Title", "", "dQw4w9WgXcQ"),
	yt("NA.Title [dQw4w9WgXcQ].mkv", "Title", "", "dQw4w9WgXcQ"),
	yt("Native Speaker [dQw4w9WgXcQ].mkv", "Native Speaker", "", "dQw4w9WgXcQ"),
	yt("NASA Launch [dQw4w9WgXcQ].mkv", "NASA Launch", "", "dQw4w9WgXcQ"),
	yt("NA [dQw4w9WgXcQ].mkv", "NA", "", "dQw4w9WgXcQ"),
	yt("Title [Official Video] [dQw4w9WgXcQ].mkv", "Title [Official Video]", "", "dQw4w9WgXcQ"),
	yt("Title (Official Video) [dQw4w9WgXcQ].mkv", "Title (Official Video)", "", "dQw4w9WgXcQ"),
	yt("Title (Official Video) (dQw4w9WgXcQ).mkv", "Title (Official Video)", "", "dQw4w9WgXcQ"),
	yt("[Live] Title [dQw4w9WgXcQ].mkv", "[Live] Title", "", "dQw4w9WgXcQ"),
	yt("[4K] Title (2023) [dQw4w9WgXcQ].mkv", "[4K] Title (2023)", "", "dQw4w9WgXcQ"),
	yt("Title [1] [dQw4w9WgXcQ].mkv", "Title [1]", "", "dQw4w9WgXcQ"),
	yt("Title ] [dQw4w9WgXcQ].mkv", "Title ]", "", "dQw4w9WgXcQ"),
	yt("Title [ [dQw4w9WgXcQ].mkv", "Title [", "", "dQw4w9WgXcQ"),
	yt("🔥 Title 🔥 [dQw4w9WgXcQ].mkv", "🔥 Title 🔥", "", "dQw4w9WgXcQ"),
	yt("😀 [dQw4w9WgXcQ].mkv", "😀", "", "dQw4w9WgXcQ"),
	yt("日本語のタイトル [dQw4w9WgXcQ].mkv", "日本語のタイトル", "", "dQw4w9WgXcQ"),
	yt("Заголовок видео [dQw4w9WgXcQ].mkv", "Заголовок видео", "", "dQw4w9WgXcQ"),
	yt("عنوان [dQw4w9WgXcQ].mkv", "عنوان", "", "dQw4w9WgXcQ"),
	yt("What？ ｜ Why＂ ⧸ Where： [dQw4w9WgXcQ].mkv", "What? | Why\" / Where:", "", "dQw4w9WgXcQ"),
	yt("A＜B＞C＊ [dQw4w9WgXcQ].mkv", "A<B>C*", "", "dQw4w9WgXcQ"),
	yt("Back⧹Slash [dQw4w9WgXcQ].mkv", "Back\\Slash", "", "dQw4w9WgXcQ"),
	yt("A／B [dQw4w9WgXcQ].mkv", "A/B", "", "dQw4w9WgXcQ"),
	yt("Title with trailing dots... [dQw4w9WgXcQ].mkv", "Title with trailing dots...", "", "dQw4w9WgXcQ"),
	yt("Title - Part 2 [dQw4w9WgXcQ].mkv", "Title - Part 2", "", "dQw4w9WgXcQ"),
	yt("Title - 1080p [dQw4w9WgXcQ].mkv", "Title - 1080p", "", "dQw4w9WgXcQ"),
	yt("S01E01 Title [dQw4w9WgXcQ].mkv", "S01E01 Title", "", "dQw4w9WgXcQ"),
	yt("Title [dQw4w9WgXcQ].f137.mp4", "Title", "", "dQw4w9WgXcQ"),
	yt("Title [dQw4w9WgXcQ] (1).mkv", "Title", "", "dQw4w9WgXcQ"),
	// not ids
	yt("Title [Compilation].mkv", "Title [Compilation]", "", ""),
	yt("Title [Remastered].mkv", "Title [Remastered]", "", ""),
	yt("Title [Documentary].mkv", "Title [Documentary]", "", ""),
	yt("Title [compilation].mkv", "Title [compilation]", "", ""),
	yt("Title (Directorcut).mkv", "Title (Directorcut)", "", ""),
	yt("Title [Unabridged].mkv", "Title [Unabridged]", "", ""),
	yt("Title [Remastered4K].mkv", "Title [Remastered4K]", "", ""),
	yt("Title [dQw4w9WgXc].mkv", "Title [dQw4w9WgXc]", "", ""),
	yt("Title [dQw4w9WgXcQa].mkv", "Title [dQw4w9WgXcQa]", "", ""),
	yt("Title [dQw4w9WgXc Q].mkv", "Title [dQw4w9WgXc Q]", "", ""),
	yt("Title [dQw4w9WgXc!].mkv", "Title [dQw4w9WgXc!]", "", ""),
	yt("Title [dQw4w9WgXcé].mkv", "Title [dQw4w9WgXcé]", "", ""),
	yt("Title [].mkv", "Title []", "", ""),
	yt("Title ().mkv", "Title ()", "", ""),
	yt("Title.mkv", "Title", "", ""),
	yt("Title", "Title", "", ""),
	yt("Title [COMPILATION].mkv", "Title [COMPILATION]", "", ""),
	yt("Title [DIRECTORCUT].mkv", "Title [DIRECTORCUT]", "", ""),
	yt("Title [FullEpisode].mkv", "Title [FullEpisode]", "", ""),
	yt("Title [HighQuality].mkv", "Title [HighQuality]", "", ""),
	yt("dQw4w9WgXcQ.mp4", "dQw4w9WgXcQ", "", "dQw4w9WgXcQ"),
	yt("-abcdefghij.mp4", "-abcdefghij", "", "-abcdefghij"),
	yt("", "", "", ""),
	yt("   ", "", "", ""),
	yt("[dQw4w9WgXcQ]", "dQw4w9WgXcQ", "", "dQw4w9WgXcQ"),
	yt("Channel Name/20230115 - Title [dQw4w9WgXcQ].mkv", "Title", "2023-01-15", "dQw4w9WgXcQ"),
}

func TestTTYouTubeVideos(t *testing.T) {
	rows := append(append([]yrow{}, plainYouTube...), genYouTubeRows()...)
	for i, r := range rows {
		o := map[string]string{}
		if r.bug != "" {
			o["bug"] = r.bug
		}
		run(t, i, r.in, o, func(t *testing.T) {
			got := ParseYouTubeVideo(r.in)
			if got.Title != r.title || got.UploadDate != r.date || got.VideoID != r.id {
				t.Errorf("got %+v, want title=%q date=%q id=%q", got, r.title, r.date, r.id)
			}
			checkSane(t, r.in, got.Title)
		})
	}
	t.Logf("%d youtube video rows", len(rows))
}

func TestTTChannelFolders(t *testing.T) {
	const uc = "UCabcdefghijklmnopqrstuv" // 24 chars
	rows := []struct {
		in, name, id, bug string
	}{
		{"Some Channel [" + uc + "]", "Some Channel", uc, ""},
		{"Some Channel (" + uc + ")", "Some Channel", uc, ""},
		{"Some Channel[" + uc + "]", "Some Channel", uc, ""},
		{"Some Channel - [" + uc + "]", "Some Channel", uc, ""},
		{"Some Channel", "Some Channel", "", ""},
		{"Some Channel [" + uc[:23] + "]", "Some Channel [" + uc[:23] + "]", "", ""},
		{"Some Channel [" + uc + "x]", "Some Channel [" + uc + "x]", "", ""},
		{"Some Channel [UC-_-_-_-_-_-_-_-_-_-_-_]", "Some Channel", "UC-_-_-_-_-_-_-_-_-_-_-_", ""},
		{"Some Channel [UCabcdefghijklmnopqrstu!]", "Some Channel [UCabcdefghijklmnopqrstu!]", "", ""},
		{"Some Channel [ucabcdefghijklmnopqrstuv]", "Some Channel [ucabcdefghijklmnopqrstuv]", "", ""},
		{"Some Channel [UDabcdefghijklmnopqrstuv]", "Some Channel [UDabcdefghijklmnopqrstuv]", "", ""},
		{"Some Channel [HCabcdefghijklmnopqrstuv]", "Some Channel [HCabcdefghijklmnopqrstuv]", "", ""},
		{"@somehandle", "@somehandle", "", ""},
		{"@somehandle [" + uc + "]", "@somehandle", uc, ""},
		{"@some.handle_1-x", "@some.handle_1-x", "", ""},
		{"Channel ｜ With ＂Quotes＂ ： Colon", "Channel | With \"Quotes\" : Colon", "", ""},
		{"Channel ⧸ Slash [" + uc + "]", "Channel / Slash", uc, ""},
		{"NA", "NA", "", ""},
		{"NA [" + uc + "]", "NA", uc, ""},
		{"[Official] Channel", "[Official] Channel", "", ""},
		{"[Official] Channel [" + uc + "]", "[Official] Channel", uc, ""},
		{"Channel (Official)", "Channel (Official)", "", ""},
		{"Channel (Official) (" + uc + ")", "Channel (Official)", uc, ""},
		{"日本語チャンネル [" + uc + "]", "日本語チャンネル", uc, ""},
		{"Канал [" + uc + "]", "Канал", uc, ""},
		{"🔥 Channel 🔥", "🔥 Channel 🔥", "", ""},
		{"[" + uc + "]", "[" + uc + "]", "", ""},
		{"Videos/Some Channel [" + uc + "]", "Some Channel", uc, ""},
		{"Some Channel [" + uc + "]/", "Some Channel", uc, ""},
		{" Some Channel ", "Some Channel", "", ""},
		{"", "", "", ""},
		{"Playlist Name [PLabcdefghijklmnopqrstuvwxyz0123456]", "Playlist Name [PLabcdefghijklmnopqrstuvwxyz0123456]", "", ""},
		{"Some Channel [" + uc + "] [extra]", "Some Channel", uc, ""},
	}
	for i, r := range rows {
		o := map[string]string{}
		if r.bug != "" {
			o["bug"] = r.bug
		}
		run(t, i, r.in, o, func(t *testing.T) {
			got := ParseChannelFolder(r.in)
			if got.Name != r.name || got.ChannelID != r.id {
				t.Errorf("got %+v, want name=%q id=%q", got, r.name, r.id)
			}
		})
	}
}
