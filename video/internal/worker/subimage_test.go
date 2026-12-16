package worker

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"testing"
)

func TestSubtitleImageClient(t *testing.T) {
	answer := func(format, idxLen, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != PathSubtitleImage || r.Method != http.MethodPost {
				t.Errorf("%s %s", r.Method, r.URL.Path)
			}
			w.Header().Set(HeaderSubtitleImageFormat, format)
			w.Header().Set(HeaderIndexLength, idxLen)
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			_, _ = io.WriteString(w, body)
		}
	}
	ctx := context.Background()
	c := srv(t, answer(SubtitleImageVobSub, "4", "idx!sub-data"))
	res, err := c.SubtitleImage(ctx, SubtitleImageRequest{Root: "r", Path: "a.sub"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Data)
	res.Data.Close()
	if res.Format != SubtitleImageVobSub || string(res.Index) != "idx!" || string(b) != "sub-data" || res.DataSize != 8 {
		t.Fatalf("%+v %q", res, b)
	}
	c = srv(t, answer(SubtitleImagePGS, "0", "PGdata"))
	if res, err = c.SubtitleImage(ctx, SubtitleImageRequest{}); err != nil || res.Index != nil || res.DataSize != 6 {
		t.Fatalf("%+v %v", res, err)
	}
	res.Data.Close()
	for name, h := range map[string]http.HandlerFunc{
		"format":        answer("png", "0", "x"),
		"pgs index":     answer(SubtitleImagePGS, "1", "xy"),
		"vobsub no idx": answer(SubtitleImageVobSub, "0", "xy"),
		"index length":  answer(SubtitleImageVobSub, "-1", "xy"),
		"index > body":  answer(SubtitleImageVobSub, "5", "xy"),
		"empty data":    answer(SubtitleImageVobSub, "2", "xy"),
	} {
		if _, err := srv(t, h).SubtitleImage(ctx, SubtitleImageRequest{}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
