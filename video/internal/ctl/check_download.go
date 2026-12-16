package ctl

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

func init() {
	registerFlow("downloads", "every download level of the first items: options, create, fetch everything, delete", checkDownloads)
}

// checkDownloads holds each level the server offers for an item to what
// the server promises: an unavailable level is refused at create with its
// reason, an available one fetches completely (an encoded level's CODECS
// matching its init segment), an encoded grant is ready at once, and its
// video estimate stays under the level's ceiling.
func checkDownloads(k *checker, args []string) error {
	fs := k.flags("check downloads")
	prof := fs.String("device-profile", defaultProfile, "capabilities to claim: "+strings.Join(profileNames(), "|"))
	maxItems := fs.Int("max", 1, "most items to check (0: all)")
	itemID := fs.String("item", "", "check this item only")
	levelList := fs.String("levels", "highest,high,medium,low", "comma-separated levels to check")
	fetch := fs.Bool("fetch", true, "fetch every available level completely (an encode can take a while)")
	wait := fs.Duration("wait", 5*time.Minute, "how long a grant may stay preparing")
	if _, err := parse(fs, args, 0, 0); err != nil {
		return err
	}
	caps, ok := capabilities(*prof)
	if !ok {
		return usagef("unknown device profile %q (%s)", *prof, strings.Join(profileNames(), ", "))
	}
	var (
		levels []apigen.DownloadLevel
		err    error
	)
	for _, l := range strings.Split(*levelList, ",") {
		l = strings.TrimSpace(l)
		switch apigen.DownloadLevel(l) {
		case apigen.DownloadLevelHighest, apigen.DownloadLevelHigh, apigen.DownloadLevelMedium, apigen.DownloadLevelLow:
			levels = append(levels, apigen.DownloadLevel(l))
		default:
			return usagef("unknown level %q", l)
		}
	}
	var items []*apigen.ItemDetail
	if *itemID != "" {
		d, err := k.detail(*itemID)
		if err != nil {
			k.fail("item %s: %v", *itemID, err)
			return nil
		}
		items = append(items, d)
	} else if items, err = k.playableItems(*maxItems); err != nil {
		k.fail("%v", err)
		return nil
	}
	if len(items) == 0 {
		k.fail("no playable items visible")
		return nil
	}
	for _, d := range items {
		name := fmt.Sprintf("item %s %q", d.ID, d.Title)
		r, err := k.cl.GetDownloadOptionsWithResponse(k.ctx, apigen.DownloadOptionsRequest{ItemID: d.ID, Capabilities: caps})
		if err := check(r, err); err != nil {
			k.fail("%s: options: %v", name, err)
			continue
		}
		o := r.JSON200
		k.pass("%s: options for %d levels", name, len(o.Levels))
		for _, l := range o.Levels {
			if slices.Contains(levels, l.Level) {
				k.downloadLevel(name+" level "+string(l.Level), d.ID, o, l, caps, *fetch, *wait)
			}
		}
	}
	return nil
}

// downloadLevel checks one level of an item's download options.
func (k *checker) downloadLevel(name, item string, o *apigen.DownloadOptions, l apigen.DownloadLevelOption, caps apigen.Capabilities, fetch bool, wait time.Duration) {
	encoded := l.Level != apigen.DownloadLevelHighest
	req := apigen.DownloadRequest{ItemID: item, Capabilities: caps, Level: l.Level}
	r, err := k.cl.CreateDownloadWithResponse(k.ctx, req)
	if !l.Available {
		reason := str((*string)(l.Reason))
		var pe *ProblemError
		switch err := check(r, err); {
		case err == nil:
			k.fail("%s: unavailable (%s) but created", name, reason)
			k.deleteDownload(r.JSON201.ID)
		case !errors.As(err, &pe) || pe.Status != http.StatusUnprocessableEntity:
			k.fail("%s: unavailable (%s): create answered %v", name, reason, err)
		case reason != "video_unsupported" && !strings.HasPrefix(str(pe.Problem.Detail), reason):
			k.fail("%s: unavailable (%s): create's detail is %q", name, reason, str(pe.Problem.Detail))
		default:
			k.pass("%s: unavailable (%s), refused at create (%s)", name, reason, pe.Problem.Code)
		}
		return
	}
	if v := l.Video; encoded && v != nil {
		if v.Codec != apigen.Hevc {
			k.fail("%s: encoded as %s, want hevc", name, v.Codec)
		}
		if v.MaxBitRate != nil && l.VideoEstimatedBytes != nil {
			// The encoder's VBV ceiling bounds the whole video.
			bound := *v.MaxBitRate / 8 * o.DurationMs / 1000
			if *l.VideoEstimatedBytes > bound {
				k.fail("%s: video estimate %d bytes over the ceiling's %d", name, *l.VideoEstimatedBytes, bound)
			}
		}
	}
	if err := check(r, err); err != nil {
		k.fail("%s: create: %v", name, err)
		return
	}
	dl := r.JSON201
	defer k.deleteDownload(dl.ID)
	if encoded && dl.State != apigen.DownloadStateReady {
		k.fail("%s: an encoded grant is %s at create, want ready", name, dl.State)
		return
	}
	for deadline := time.Now().Add(wait); dl.State == apigen.DownloadStatePreparing; {
		if time.Now().After(deadline) {
			k.fail("%s: still preparing after %s", name, wait)
			return
		}
		select {
		case <-k.ctx.Done():
			return
		case <-time.After(time.Second):
		}
		g, err := k.cl.GetDownloadWithResponse(k.ctx, dl.ID)
		if err := check(g, err); err != nil {
			k.fail("%s: get: %v", name, err)
			return
		}
		dl = g.JSON200
	}
	if dl.State != apigen.DownloadStateReady || dl.URL == nil {
		k.fail("%s: grant %s, want ready", name, dl.State)
		return
	}
	if !fetch {
		k.pass("%s: ready", name)
		return
	}
	m, u, err := newMediaFetcher(k.cmdCtx, k.sess.base, dl.URL)
	if err != nil {
		k.fail("%s: %v", name, err)
		return
	}
	f := &dlFetch{c: k.cmdCtx, m: m, seen: map[string]bool{}, media: true}
	if err := f.run(u, dl); err != nil {
		k.fail("%s: fetch: %v", name, err)
		return
	}
	if encoded {
		g, err := k.cl.GetDownloadWithResponse(k.ctx, dl.ID)
		if err := check(g, err); err != nil {
			k.fail("%s: get: %v", name, err)
			return
		}
		e, t := g.JSON200.EncodedSegments, g.JSON200.TotalSegments
		if e == nil || t == nil || *e != *t {
			k.fail("%s: encoded_segments %s of %s after a full fetch", name, optInt(e), optInt(t))
			return
		}
	}
	k.pass("%s: fetched %d resources, %d bytes", name, f.resources, f.bytes)
}

// deleteDownload deletes a grant the check made.
func (k *checker) deleteDownload(id string) {
	r, err := k.cl.DeleteDownloadWithResponse(k.ctx, id)
	if err := check(r, err); err != nil {
		k.fail("delete download %s: %v", id, err)
	}
}

func optInt(p *int32) string {
	if p == nil {
		return "unknown"
	}
	return fmt.Sprint(*p)
}
