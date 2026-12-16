package ctl

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
)

// A check that cannot fail is a defect. Each case below makes the playback
// fake misbehave in one way and demands that `check playback` (or `check
// progress`) fails with a FAIL line. A subtest that fails here means the
// check stayed green against that misbehaviour.

func TestXCheckPlaybackDetects(t *testing.T) {
	isFile := func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/file") }
	isSeg := func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, ".m4s") }
	isMaster := pathEnds("hls/master.m3u8")
	isVideoPL := pathEnds("hls/v/media.m3u8")
	isAudioPL := pathEnds("hls/a1/media.m3u8")
	hdr := func(k, v string) func(*http.Request, *httptest.ResponseRecorder) {
		return func(_ *http.Request, rec *httptest.ResponseRecorder) {
			if v == "" {
				rec.Header().Del(k)
			} else {
				rec.Header().Set(k, v)
			}
		}
	}
	sub := func(old, new string) func(*http.Request, *httptest.ResponseRecorder) {
		return func(_ *http.Request, rec *httptest.ResponseRecorder) { replaceBody(rec, old, new) }
	}
	type tc struct {
		name  string
		match func(*http.Request) bool
		edit  func(*http.Request, *httptest.ResponseRecorder)
		want  string // a substring of a FAIL line ("" any)
	}
	cases := []tc{
		// direct play
		{"file Content-Type text/plain", isFile, hdr("Content-Type", "text/plain"), "Content-Type"},
		{"file without Accept-Ranges", isFile, hdr("Accept-Ranges", ""), ""},
		{"file without nosniff", isFile, hdr("X-Content-Type-Options", ""), "nosniff"},
		{"file without Referrer-Policy", isFile, hdr("Referrer-Policy", ""), "Referrer-Policy"},
		{"file with CORS", isFile, hdr("Access-Control-Allow-Origin", "*"), "CORS"},
		{"file not an mp4", func(r *http.Request) bool { return isFile(r) && r.Header.Get("Range") == "bytes=0-1023" },
			func(_ *http.Request, rec *httptest.ResponseRecorder) {
				setBody(rec, strings.Repeat("\x1a\x45\xdf\xa3", 256))
			}, ""},
		{"Range ignored (200)", func(r *http.Request) bool { return isFile(r) && r.Method == "GET" && r.Header.Get("Range") != "" },
			func(_ *http.Request, rec *httptest.ResponseRecorder) {
				rec.Code = 200
				rec.Header().Del("Content-Range")
			}, ""},
		{"wrong Content-Range", func(r *http.Request) bool { return isFile(r) && r.Header.Get("Range") == "bytes=0-1023" },
			hdr("Content-Range", "bytes 1-1024/5000"), ""},
		{"no 416 past the end", func(r *http.Request) bool { return isFile(r) && strings.HasSuffix(r.Header.Get("Range"), "-") },
			func(_ *http.Request, rec *httptest.ResponseRecorder) { rec.Code = 200; setBody(rec, "x") }, "416"},
		// playlists
		{"master public cache", isMaster, hdr("Cache-Control", "public, max-age=600"), "Cache-Control"},
		{"media playlist without Cache-Control", isVideoPL, hdr("Cache-Control", ""), "Cache-Control"},
		{"segment no-store", isSeg, hdr("Cache-Control", "no-store"), "Cache-Control"},
		{"segment public", isSeg, hdr("Cache-Control", "public, max-age=3600"), "Cache-Control"},
		{"video playlist without ENDLIST", isVideoPL, sub("#EXT-X-ENDLIST\n", ""), "ENDLIST"},
		{"video playlist version 6", isVideoPL, sub("VERSION:7", "VERSION:6"), "version"},
		{"video playlist type EVENT", isVideoPL, sub("PLAYLIST-TYPE:VOD", "PLAYLIST-TYPE:EVENT"), "VOD"},
		{"video playlist without MAP", isVideoPL, sub("#EXT-X-MAP:URI=\"init.mp4\"\n", ""), "MAP"},
		{"video playlist without INDEPENDENT-SEGMENTS", isVideoPL, sub("#EXT-X-INDEPENDENT-SEGMENTS\n", ""), "INDEPENDENT"},
		{"target duration too small", isVideoPL, sub("TARGETDURATION:6", "TARGETDURATION:2"), "target duration"},
		{"video playlist 10 s short", isVideoPL, func(_ *http.Request, rec *httptest.ResponseRecorder) {
			replaceBody(rec, "#EXTINF:6.000,\n0.m4s\n#EXTINF:6.000,\n1.m4s\n", "")
		}, ""},
		{"init is not an mp4", pathEnds("hls/v/init.mp4"), func(_ *http.Request, rec *httptest.ResponseRecorder) { setBody(rec, "GARBAGEGARBAGEGARBAGE") }, "init"},
		{"segment is not a fragment", isSeg, func(_ *http.Request, rec *httptest.ResponseRecorder) { setBody(rec, "GARBAGEGARBAGEGARBAGE") }, "segment"},
		{"last segment 404", pathEnds("hls/v/7.m4s"), func(_ *http.Request, rec *httptest.ResponseRecorder) { rec.Code = 404; setBody(rec, "{}") }, "segment"},
		{"init 404", pathEnds("hls/a1/init.mp4"), func(_ *http.Request, rec *httptest.ResponseRecorder) { rec.Code = 404; setBody(rec, "{}") }, "init"},
		// audio and video must agree
		{"audio cut elsewhere (same total)", isAudioPL, sub("#EXTINF:6.000,\n0.m4s\n#EXTINF:6.000,\n1.m4s\n", "#EXTINF:5.000,\n0.m4s\n#EXTINF:7.000,\n1.m4s\n"), "segment boundaries"},
		{"audio 1.5 s longer", isAudioPL, sub("#EXTINF:3.000,\n7.m4s", "#EXTINF:4.500,\n7.m4s"), ""},
		{"audio rendition missing", isMaster, func(_ *http.Request, rec *httptest.ResponseRecorder) {
			var keep []string
			for _, l := range strings.Split(rec.Body.String(), "\n") {
				if !strings.Contains(l, "TYPE=AUDIO") || strings.Contains(l, "a1/") {
					keep = append(keep, l)
				}
			}
			setBody(rec, strings.Join(keep, "\n"))
		}, "audio renditions"},
		// variant attributes
		{"CODECS names the wrong video codec", isMaster, sub("avc1.64001f", "hvc1.2.4.L93.B0"), "CODECS"},
		{"CODECS without any audio codec", isMaster, sub(",mp4a.40.2\"", "\""), "CODECS"},
		{"CODECS audio codec wrong (ec-3 for AAC)", isMaster, sub("mp4a.40.2", "ec-3"), "CODECS"},
		{"CODECS video string is junk", isMaster, sub("avc1.64001f", "avc1.zzzz"), "CODECS"},
		{"no RESOLUTION", isMaster, sub("RESOLUTION=1280x720,", ""), "RESOLUTION"},
		{"wrong RESOLUTION", isMaster, sub("1280x720", "640x360"), "RESOLUTION"},
		{"no VIDEO-RANGE", isMaster, sub("VIDEO-RANGE=SDR,", ""), "VIDEO-RANGE"},
		{"no BANDWIDTH", isMaster, sub("BANDWIDTH=900000,", ""), "BANDWIDTH"},
		{"AUDIO group dangling", isMaster, sub("AUDIO=\"aud\"", "AUDIO=\"nope\""), "AUDIO group"},
		// subtitles
		{"subtitle rendition missing from master", isMaster, func(_ *http.Request, rec *httptest.ResponseRecorder) {
			var keep []string
			for _, l := range strings.Split(rec.Body.String(), "\n") {
				if !strings.Contains(l, "TYPE=SUBTITLES") {
					keep = append(keep, l)
				}
			}
			setBody(rec, strings.Join(keep, "\n"))
		}, "subtitle"},
		{"subtitle vtt 404", pathHas("/subs/"), func(_ *http.Request, rec *httptest.ResponseRecorder) { rec.Code = 404; setBody(rec, "{}") }, "subtitle"},
		{"subtitle not WebVTT", pathHas("/subs/"), func(_ *http.Request, rec *httptest.ResponseRecorder) {
			setBody(rec, "1\n00:00:01,000 --> 00:00:02,000\nhi\n")
		}, "WebVTT"},
		{"subtitle Content-Type text/plain", pathHas("/subs/"), hdr("Content-Type", "text/plain"), "Content-Type"},
		{"subtitle without nosniff", pathHas("/subs/"), hdr("X-Content-Type-Options", ""), "nosniff"},
		// the session itself
		{"duration_ms zero", pathEnds("/playback/sessions"), sub(`"duration_ms":45000`, `"duration_ms":0`), "duration"},
		{"expires_at in the past", func(r *http.Request) bool { return r.Method == "POST" && pathEnds("/playback/sessions")(r) },
			func(_ *http.Request, rec *httptest.ResponseRecorder) {
				var m map[string]any
				json.Unmarshal(rec.Body.Bytes(), &m)
				m["expires_at"] = 1000
				b, _ := json.Marshal(m)
				setBody(rec, string(b))
			}, "expires_at"},
		{"next_item_id wrong", func(r *http.Request) bool { return r.Method == "POST" && pathEnds("/playback/sessions")(r) },
			func(_ *http.Request, rec *httptest.ResponseRecorder) {
				var m map[string]any
				json.Unmarshal(rec.Body.Bytes(), &m)
				m["next_item_id"] = itemMovie
				b, _ := json.Marshal(m)
				setBody(rec, string(b))
			}, "next_item_id"},
		{"stop fails", func(r *http.Request) bool { return r.Method == "DELETE" },
			func(_ *http.Request, rec *httptest.ResponseRecorder) { rec.Code = 500; setBody(rec, "{}") }, "stop"},
		{"get hands out other URLs", func(r *http.Request) bool {
			return r.Method == "GET" && strings.Contains(r.URL.Path, "/playback/sessions/")
		}, func(_ *http.Request, rec *httptest.ResponseRecorder) {
			replaceBody(rec, "/api/v1/play/", "/api/v1/play/00000000-0000-4000-8000-000000000000/")
		}, "get changed the session"},
		{"list omits the live session", func(r *http.Request) bool { return r.Method == "GET" && pathEnds("/playback/sessions")(r) },
			func(_ *http.Request, rec *httptest.ResponseRecorder) { setBody(rec, `{"items":[],"next_cursor":null}`) },
			"not among the caller's play sessions"},
		{"ended session not told apart", func(r *http.Request) bool {
			return r.Method == "GET" && strings.Contains(r.URL.Path, "/playback/sessions/")
		}, func(_ *http.Request, rec *httptest.ResponseRecorder) {
			if rec.Code == 404 {
				replaceBody(rec, "play_session_ended", "not_found")
			}
		}, "want 404 play_session_ended"},
		{"expires_at not 24 h after creation", func(r *http.Request) bool { return r.Method == "POST" && pathEnds("/playback/sessions")(r) },
			func(_ *http.Request, rec *httptest.ResponseRecorder) {
				var m map[string]any
				json.Unmarshal(rec.Body.Bytes(), &m)
				m["expires_at"] = m["created_at"].(float64) + 6*3600*1000
				b, _ := json.Marshal(m)
				setBody(rec, string(b))
			}, "24 hours after created_at"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := newSignedPlayFake(t)
			rewrite(p, c.match, c.edit)
			r := p.run("check", "playback", "--profiles", "iphone", "--probe=false")
			mustFail(t, r, c.want)
			p.checkClean(t)
		})
	}
}

// wrong mode: the check must notice a mode the media cannot have.
func TestXCheckPlaybackWrongMode(t *testing.T) {
	create := func(r *http.Request) bool { return r.Method == "POST" && pathEnds("/playback/sessions")(r) }
	t.Run("prefer hls answered with direct", func(t *testing.T) {
		p := newSignedPlayFake(t)
		rewrite(p, create, func(r *http.Request, rec *httptest.ResponseRecorder) {
			var m map[string]any
			json.Unmarshal(rec.Body.Bytes(), &m)
			if m["mode"] == "hls" {
				m["mode"] = "direct"
				m["url"] = strings.Replace(m["url"].(string), "hls/master.m3u8", "file", 1)
			}
			b, _ := json.Marshal(m)
			setBody(rec, string(b))
		})
		mustFail(t, p.run("check", "playback", "--profiles", "iphone", "--probe=false"), "")
	})
	t.Run("mode says hls, url is the file", func(t *testing.T) {
		p := newSignedPlayFake(t)
		rewrite(p, create, func(r *http.Request, rec *httptest.ResponseRecorder) {
			replaceBody(rec, `"mode":"direct"`, `"mode":"hls"`)
		})
		mustFail(t, p.run("check", "playback", "--profiles", "iphone", "--probe=false"), "mode")
	})
	// A Matroska file must never be offered for direct play. The session
	// really is served as direct here (the fake serves MP4 bytes), so only
	// the decision is wrong; the check knows the item's container from its
	// detail and should object.
	t.Run("mkv item decided direct", func(t *testing.T) {
		p := newSignedPlayFake(t)
		done := false
		rewrite(p, create, func(r *http.Request, rec *httptest.ResponseRecorder) {
			var m map[string]any
			json.Unmarshal(rec.Body.Bytes(), &m)
			if m["item_id"] == itemEp1 && !done {
				done = true
				m["mode"] = "direct"
				m["url"] = strings.Replace(m["url"].(string), "hls/master.m3u8", "file", 1)
				p.pmu.Lock()
				p.sessions[m["id"].(string)].mode = "direct"
				p.pmu.Unlock()
			}
			b, _ := json.Marshal(m)
			setBody(rec, string(b))
		})
		// The fake's details leave the container out; the real API's
		// MediaVersion carries it.
		rewrite(p, func(r *http.Request) bool { return r.Method == "GET" && r.URL.Path == "/api/v1/items/"+itemEp1 },
			func(_ *http.Request, rec *httptest.ResponseRecorder) {
				replaceBody(rec, `"missing":false`, `"missing":false,"container":"mkv"`)
			})
		mustFail(t, p.run("check", "playback", "--profiles", "iphone", "--probe=false"), "mkv")
	})
}

// A server that accepts any signature does not fail the tampered-signature
// check's premise: the check must report it.
func TestXCheckPlaybackAcceptsForgedSignature(t *testing.T) {
	p := newSignedPlayFake(t)
	interpose(p, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if strings.HasPrefix(r.URL.Path, playPrefix) {
			parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, playPrefix), "/", 3)
			p.pmu.Lock()
			if ps := p.sessions[parts[0]]; ps != nil && len(parts) == 3 {
				parts[1] = ps.tokens[len(ps.tokens)-1]
				r.URL.Path = playPrefix + strings.Join(parts, "/")
			}
			p.pmu.Unlock()
		}
		next.ServeHTTP(w, r)
	})
	mustFail(t, p.run("check", "playback", "--profiles", "iphone", "--probe=false"), "tampered")
}

// ffprobe on garbage that starts with the right boxes: the default (probing)
// run must fail. Skipped without ffprobe.
func TestXCheckPlaybackProbeRejectsJunkSegments(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("no ffprobe")
	}
	p := newSignedPlayFake(t)
	r := p.run("check", "playback", "--profiles", "limited")
	mustFail(t, r, "ffprobe")
}

// ---- check progress ----

func eventsFilter(p *playFake, drop func(frame string) bool, edit func(string) string) {
	interpose(p, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if r.URL.Path == "/api/v1/events" {
			next.ServeHTTP(&lineFilter{ResponseWriter: w, drop: drop, edit: edit}, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func TestXCheckProgressDetects(t *testing.T) {
	dropType := func(typ string) func(*playFake) {
		return func(p *playFake) {
			eventsFilter(p, func(f string) bool { return strings.Contains(f, "event: "+typ+"\n") }, nil)
		}
	}
	home := func(edit func(m map[string]any, p *playFake)) func(*playFake) {
		return func(p *playFake) {
			rewrite(p, pathEnds("/api/v1/home"), func(_ *http.Request, rec *httptest.ResponseRecorder) {
				var m map[string]any
				json.Unmarshal(rec.Body.Bytes(), &m)
				edit(m, p)
				b, _ := json.Marshal(m)
				setBody(rec, string(b))
			})
		}
	}
	cases := []struct {
		name  string
		setup func(p *playFake)
		want  string
	}{
		{"no hello on the stream", dropType("hello"), "hello"},
		{"playback.started never arrives", dropType("playback.started"), "playback.started"},
		{"playback.progress never arrives", dropType("playback.progress"), "playback.progress"},
		{"playback.stopped never arrives", dropType("playback.stopped"), "playback.stopped"},
		{"user_data.changed never arrives", dropType("user_data.changed"), "user_data.changed"},
		{"events carry another device id", func(p *playFake) {
			eventsFilter2(p)
		}, "playback"},
		{"continue watching always empty", home(func(m map[string]any, _ *playFake) { m["continue_watching"] = []any{} }), "continue watching"},
		{"continue watching never drops the played item", home(func(m map[string]any, p *playFake) {
			it, _ := fakeItemByID(itemEp1)
			m["continue_watching"] = []any{p.summary(it)}
		}), "still in continue watching"},
		{"next up always empty", home(func(m map[string]any, _ *playFake) { m["next_up"] = []any{} }), "next up"},
		// Next up that does not depend on playback at all: it was already
		// there before, so nothing advanced. The check reads next up only
		// after the item was played.
		{"next up static (never advances)", home(func(m map[string]any, p *playFake) {
			it, _ := fakeItemByID(itemEp2)
			m["next_up"] = []any{p.summary(it)}
		}), ""},
		{"played flag never set", func(p *playFake) {
			rewrite(p, func(r *http.Request) bool { return r.Method == "GET" && strings.Contains(r.URL.Path, "/api/v1/items/") },
				func(_ *http.Request, rec *httptest.ResponseRecorder) {
					replaceBody(rec, `"played":true`, `"played":false`)
				})
		}, "after finishing"},
		{"play count never raised", func(p *playFake) {
			rewrite(p, func(r *http.Request) bool { return r.Method == "GET" && strings.Contains(r.URL.Path, "/api/v1/items/") },
				func(_ *http.Request, rec *httptest.ResponseRecorder) {
					replaceBody(rec, `"play_count":1`, `"play_count":0`)
				})
		}, "after finishing"},
		{"progress on a stopped session accepted", func(p *playFake) {
			interpose(p, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
				if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/progress") {
					b := make([]byte, 200)
					n, _ := r.Body.Read(b)
					if strings.Contains(string(b[:n]), `"position_ms":1,`) {
						w.WriteHeader(204)
						return
					}
					r.Body = io.NopCloser(strings.NewReader(string(b[:n])))
				}
				next.ServeHTTP(w, r)
			})
		}, "stopped play session"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := newSignedPlayFake(t)
			p.addPeer(t)
			c.setup(p)
			r := p.run("check", "progress", "--peer", "peer", "--wait", "700ms")
			mustFail(t, r, c.want)
			p.checkClean(t)
		})
	}
}

func eventsFilter2(p *playFake) {
	interpose(p, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if r.URL.Path == "/api/v1/events" {
			next.ServeHTTP(&lineFilter{ResponseWriter: w, edit: func(f string) string {
				return strings.ReplaceAll(f, deviceMain, "88888888-8888-4888-8888-888888888888")
			}}, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
