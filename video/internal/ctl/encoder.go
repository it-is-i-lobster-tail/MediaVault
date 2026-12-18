package ctl

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

// A transcoding session keeps the encoder it was created with. When the
// video of a GPU session (nvenc, vaapi, videotoolbox) cannot be served (the GPU may have gone, or
// may not take the file), its video renditions answer 422
// playback_unsupported and only a new session (which the server makes
// software) plays; an app does that on its own, so `play` and `check
// playback` do it too, once, and say so.

// gpuGone reports whether the video of a GPU session is refused as
// unsupported: it fetches what a player fetches first (the multivariant
// playlist, the first variant's media playlist and its init segment).
// Other sessions are not fetched.
func gpuGone(c *cmdCtx, base string, ps *apigen.PlaySession) (bool, error) {
	if ps.Video.Encoder == nil || *ps.Video.Encoder == apigen.Software || ps.Mode != apigen.PlaybackModeHls {
		return false, nil
	}
	m, u, err := newMediaFetcher(c, base, ps.URL)
	if err != nil {
		return false, err
	}
	_, b, err := m.getOK(u, maxPlaylistBody)
	if err != nil {
		return false, err
	}
	master, err := parseMaster(b)
	if err != nil {
		return false, fmt.Errorf("multivariant playlist: %w", err)
	}
	if len(master.Variants) == 0 {
		return false, errors.New("multivariant playlist without variants")
	}
	vu, err := m.resolve(u, master.Variants[0].URI)
	if err != nil {
		return false, err
	}
	_, b, err = m.getOK(vu, maxPlaylistBody)
	if err != nil {
		return false, err
	}
	pl, err := parseMediaPlaylist(b)
	if err != nil {
		return false, fmt.Errorf("video playlist %s: %w", m.short(vu), err)
	}
	iu, err := m.resolve(vu, pl.MapURI)
	if err != nil {
		return false, err
	}
	resp, b, err := m.get("GET", iu, nil, maxMediaBody)
	if err != nil {
		return false, err
	}
	return unsupportedAnswer(resp, b), nil
}

// unsupportedAnswer reports whether a signed response is 422
// playback_unsupported.
func unsupportedAnswer(resp *http.Response, body []byte) bool {
	if resp.StatusCode != http.StatusUnprocessableEntity {
		return false
	}
	var p apigen.Problem
	return json.Unmarshal(body, &p) == nil && p.Code == "playback_unsupported"
}

// replaceGoneGPU returns r, or, when r's session is a GPU session
// whose video cannot be served, the answer to creating a new session from the same
// request (once: the new one is returned whatever its encoder). note says
// what happened.
func replaceGoneGPU(c *cmdCtx, cl *apigen.ClientWithResponses, req apigen.PlaySessionRequest, r *apigen.CreatePlaySessionResponse, note func(string)) (*apigen.CreatePlaySessionResponse, error) {
	ps := r.JSON201
	// Anything but a clear unsupported answer (a busy worker, a playlist
	// still being prepared) is left to the caller's own fetches.
	if gone, err := gpuGone(c, c.sess.base, ps); err != nil || !gone {
		return r, nil
	}
	was := string(*ps.Video.Encoder)
	nr, err := cl.CreatePlaySessionWithResponse(c.ctx, nil, req)
	if err := check(nr, err); err != nil {
		return nil, fmt.Errorf("new session after the video of %s session %s could not be served: %w", was, ps.ID, err)
	}
	enc := "none"
	if e := nr.JSON201.Video.Encoder; e != nil {
		enc = string(*e)
	}
	note(fmt.Sprintf("the video of %s session %s could not be served; started new session %s (encoder %s)", was, ps.ID, nr.JSON201.ID, enc))
	return nr, nil
}
