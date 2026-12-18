package worker

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
)

// Image subtitles. PGS and VobSub tracks cannot become WebVTT without OCR,
// so the worker hands them to MediaVault as they are, for the client to draw:
// nothing is decoded or re-encoded, only re-wrapped and rebased.
//
//   - PGS (hdmv_pgs_subtitle, external .sup): a .sup file, the segments as
//     the source carries them, each display set's PTS and DTS moved onto the
//     timeline described at the top of hls.go.
//   - VobSub (dvd_subtitle, external .sub with its .idx): an MPEG program
//     stream .sub and a VobSub .idx holding the size and palette and one
//     timestamp and file position per subtitle. An embedded track's .idx is
//     made from the track's codec private data (MKV and MP4 both keep the
//     size and palette there) and the .sub is rebuilt from its packets; an
//     external pair is returned as it is on disk.

// PathSubtitleImage is POST {SubtitleImageRequest}. The answer is
// application/octet-stream: the index (VobSub's .idx, HeaderIndexLength
// bytes, 0 for PGS) followed by the data (.sup or .sub), with
// HeaderSubtitleImageFormat naming which.
const PathSubtitleImage = "/v1/subtitle-image"

// Response headers of PathSubtitleImage.
const (
	HeaderSubtitleImageFormat = "X-MediaVault-Subtitle-Format"
	HeaderIndexLength         = "X-MediaVault-Index-Length"
)

// Image subtitle formats.
const (
	SubtitleImagePGS    = "pgs"
	SubtitleImageVobSub = "vobsub"
)

// Limits of an image subtitle answer.
const (
	// MaxSubtitleImageBytes caps the data part. A feature film's PGS track
	// is usually 5 to 40 MB.
	MaxSubtitleImageBytes = 256 << 20
	// MaxSubtitleIndexBytes caps a VobSub .idx (a header and one line per
	// subtitle).
	MaxSubtitleIndexBytes = 4 << 20
)

// SubtitleImageRequest asks for one image subtitle track.
type SubtitleImageRequest struct {
	Root string `json:"root"`
	Path string `json:"path"`
	// Stream is the subtitle stream index inside a media file. Nil means
	// Path is itself an image subtitle file: a .sup, or a .sub whose .idx
	// has the same name next to it.
	Stream *int `json:"stream,omitempty"`
}

// SubtitleImage is an answer of PathSubtitleImage being read.
type SubtitleImage struct {
	// Format is SubtitleImagePGS or SubtitleImageVobSub.
	Format string
	// Index is the VobSub .idx; nil for PGS.
	Index []byte
	// Data streams the .sup or .sub, DataSize bytes. The caller closes it.
	Data     io.ReadCloser
	DataSize int64
}

// SubtitleImage asks for an image subtitle track. On success the caller
// reads and closes res.Data.
func (c *Client) SubtitleImage(ctx context.Context, req SubtitleImageRequest) (*SubtitleImage, error) {
	resp, err := c.send(ctx, http.MethodPost, PathSubtitleImage, req)
	if err != nil {
		return nil, err
	}
	fail := func(msg string) (*SubtitleImage, error) {
		resp.Body.Close()
		return nil, protocolError(resp.StatusCode, PathSubtitleImage, msg)
	}
	format := resp.Header.Get(HeaderSubtitleImageFormat)
	if format != SubtitleImagePGS && format != SubtitleImageVobSub {
		return fail("unknown subtitle image format")
	}
	idxLen, err := strconv.ParseInt(resp.Header.Get(HeaderIndexLength), 10, 64)
	switch {
	case err != nil || idxLen < 0 || idxLen > MaxSubtitleIndexBytes:
		return fail("bad index length")
	case (format == SubtitleImagePGS) != (idxLen == 0):
		return fail("index length does not match the format")
	case resp.ContentLength < 0:
		return fail("response without Content-Length")
	case resp.ContentLength-idxLen > MaxSubtitleImageBytes:
		resp.Body.Close()
		return nil, &Error{Status: resp.StatusCode, Code: CodeTooLarge,
			Message: fmt.Sprintf("%s: subtitle larger than %d bytes", PathSubtitleImage, MaxSubtitleImageBytes)}
	case resp.ContentLength-idxLen <= 0:
		return fail("empty subtitle")
	}
	res := &SubtitleImage{Format: format, DataSize: resp.ContentLength - idxLen}
	if idxLen > 0 {
		res.Index = make([]byte, idxLen)
		if _, err := io.ReadFull(resp.Body, res.Index); err != nil {
			resp.Body.Close()
			return nil, fmt.Errorf("media worker %s: read index: %w", PathSubtitleImage, err)
		}
	}
	res.Data = limitedBody{Reader: io.LimitReader(resp.Body, res.DataSize), Closer: resp.Body}
	return res, nil
}
