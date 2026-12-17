package audiocore

import "context"

// Transcoding is what GET /v1/me reports about the server's representations.
type Transcoding struct {
	LossyCodec    string              `json:"lossy_codec"`    // configured lossy row: opus-mp4, aac, opus-ogg or opus-caf
	LosslessCodec string              `json:"lossless_codec"` // configured lossless row: flac-mp4 or flac
	LiveStreaming bool                `json:"live_streaming"` // uncached profiles and ?t= can stream while encoding
	Profiles      map[string][]string `json:"profiles"`       // media kind -> profile ladder, best first
}

// TranscodeReporter describes an enabled transcoding service. ok is false
// when only originals are served (no encoder).
type TranscodeReporter interface {
	Transcoding() (t Transcoding, ok bool)
}

// Transcoding asks the enabled TranscodeReporter.
func (a *App) Transcoding() (Transcoding, bool) {
	for _, m := range a.modules {
		if r, ok := m.(TranscodeReporter); ok && enabled(m) {
			return r.Transcoding()
		}
	}
	return Transcoding{}, false
}

// DeviceHoldings summarises a device's offline downloads.
type DeviceHoldings struct {
	Downloads      int   `json:"downloads"`       // download records of the device, any state
	ConfirmedFiles int   `json:"confirmed_files"` // files the device confirmed it stored
	ConfirmedBytes int64 `json:"confirmed_bytes"`
}

// HoldingsReporter reports device holdings for the admin device list.
// Devices without downloads may be left out of the map.
type HoldingsReporter interface {
	DeviceHoldings(ctx context.Context, deviceIDs []string) (map[string]DeviceHoldings, error)
}

// DeviceHoldings asks the enabled HoldingsReporter; ok is false without one.
func (a *App) DeviceHoldings(ctx context.Context, deviceIDs []string) (h map[string]DeviceHoldings, ok bool, err error) {
	for _, m := range a.modules {
		if r, is := m.(HoldingsReporter); is && enabled(m) {
			h, err = r.DeviceHoldings(ctx, deviceIDs)
			return h, true, err
		}
	}
	return nil, false, nil
}
