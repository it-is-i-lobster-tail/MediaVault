package authapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
)

func mountWith(t *testing.T, services []coregen.ServiceName) (*httpapi.Host, error) {
	t.Helper()
	ctx := context.Background()
	d, err := db.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	a, err := auth.New(d, auth.DefaultConfig(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	h, err := httpapi.New(httpapi.Options{Auth: a})
	if err != nil {
		t.Fatal(err)
	}
	_, err = Mount(h, Deps{Auth: a, Access: access.New(d, nil, nil), Services: services})
	return h, err
}

// TestServerInfoListsTheServices: a direct request is told exactly the
// services the process runs, each searched at the core; web has no
// search of its own.
func TestServerInfoListsTheServices(t *testing.T) {
	for _, services := range [][]coregen.ServiceName{
		{coregen.ServiceNameVideo},
		{coregen.ServiceNameVideo, coregen.ServiceNameMusic, coregen.ServiceNameAudiobooks, coregen.ServiceNamePodcasts, coregen.ServiceNameWeb},
	} {
		h, err := mountWith(t, services)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		h.Handler().ServeHTTP(rec, httptest.NewRequest("GET", BaseURL+"/server", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%v: %d %s", services, rec.Code, rec.Body)
		}
		var info coregen.ServerInfo
		if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(info.Services, services) {
			t.Errorf("services %v, want %v", info.Services, services)
		}
		search := map[coregen.ServiceName]*coregen.ServiceSearch{
			coregen.ServiceNameVideo: info.Search.Video, coregen.ServiceNameMusic: info.Search.Music,
			coregen.ServiceNameAudiobooks: info.Search.Audiobooks, coregen.ServiceNamePodcasts: info.Search.Podcasts,
		}
		for sv, at := range search {
			switch {
			case !slices.Contains(services, sv):
				if at != nil {
					t.Errorf("%v: search lists %s, which is not served", services, sv)
				}
			case at == nil || at.At != coregen.EdgeSearchAtCore:
				t.Errorf("%v: search.%s is %v, want at core", services, sv, at)
			}
		}
	}
}

// TestMountNeedsServices: a server that lists no services would tell
// every app it has nothing, so mounting without them fails.
func TestMountNeedsServices(t *testing.T) {
	for _, services := range [][]coregen.ServiceName{nil, {}} {
		if _, err := mountWith(t, services); err == nil || !strings.Contains(err.Error(), "services") {
			t.Errorf("Mount with services %#v: %v", services, err)
		}
	}
}
