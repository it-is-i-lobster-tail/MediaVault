// Package server is the composition root: it builds the shared core with the
// audiobook, podcast and music modules for each API process.
package server

import (
	"context"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/audio/enroll"
	"github.com/it-is-i-lobster-tail/mediavault/audiobooks"
	"github.com/it-is-i-lobster-tail/mediavault/music"
	"github.com/it-is-i-lobster-tail/mediavault/podcasts"
	"github.com/it-is-i-lobster-tail/mediavault/shared/downloads"
)

type (
	Config          = core.Config
	PodcastConfig   = core.PodcastConfig
	PodcastSource   = core.PodcastSource
	Enrollment      = core.Enrollment
	TranscodeConfig = core.TranscodeConfig
	// EnrollmentConfig configures the enrollment listener and online issuing.
	EnrollmentConfig = core.EnrollmentConfig
)

// App is the core with the registered modules. Handler, Backup, Healthy,
// Close and the other core methods are promoted.
type App struct {
	*core.App
	Audiobooks *audiobook.Module
	Podcasts   *podcast.Module
	Music      *music.Module
	Downloads  *downloads.Module
	Enroll     *enroll.Module
}

type modules struct {
	audiobooks *audiobook.Module
	podcasts   *podcast.Module
	music      *music.Module
	downloads  *downloads.Module
	enroll     *enroll.Module
}

func newModules() modules {
	return modules{audiobook.New(), podcast.New(), music.New(), downloads.New(), enroll.New()}
}

// list is the registration order: it fixes migration order and the order in
// which shared providers (continue, bookmarks) are consulted. Downloads comes
// after the media modules: it depends on them only through core's dispatch.
func (m modules) list() []core.Module {
	return []core.Module{m.audiobooks, m.podcasts, m.music, m.downloads, m.enroll}
}

// Modules returns fresh instances of every module in registration order.
func Modules() []core.Module { return newModules().list() }

func LoadConfig(path string) (Config, error) { return core.LoadConfig(path) }
func Initialize(c Config) error              { return core.Initialize(c, Modules()...) }

func Open(c Config) (*App, error) {
	m := newModules()
	a, e := core.Open(c, m.list()...)
	if e != nil {
		return nil, e
	}
	return &App{a, m.audiobooks, m.podcasts, m.music, m.downloads, m.enroll}, nil
}
func ApproveRemoval(c Config, library, digest string) error {
	return core.ApproveRemoval(c, library, digest, Modules()...)
}
func RecoverOperator(c Config, enrollmentPath string) error {
	return core.RecoverOperator(c, enrollmentPath, Modules()...)
}

// ImportPodcasts runs podcast report ingestion (a no-op without podcasts).
func (a *App) ImportPodcasts(ctx context.Context) error { return a.Podcasts.ImportPodcasts(ctx) }
