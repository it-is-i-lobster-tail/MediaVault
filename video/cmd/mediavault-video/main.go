// Command mediavault-video is the video server on its own: `mediavault-video serve` runs
// the API, and the admin subcommands of video/servercmd work directly on
// the database.
package main

import (
	"os"

	"github.com/it-is-i-lobster-tail/mediavault/video/servercmd"
)

func main() {
	os.Exit(servercmd.Run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}
