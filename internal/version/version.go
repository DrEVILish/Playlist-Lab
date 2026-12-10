// Package version reports the running build's version string. Set Version at
// build time via -ldflags "-X github.com/drevilish/playlist-lab/internal/version.Version=v3.1.0";
// otherwise it falls back to the embedded Go VCS commit hash.
package version

import (
	"runtime/debug"
	"sync"
)

// Version may be overridden at link time with -ldflags.
var Version = ""

var (
	once     sync.Once
	resolved string
)

// String returns a human-readable version label for the UI footer, health
// endpoint, and outbound User-Agent headers.
func String() string {
	once.Do(func() {
		if Version != "" {
			resolved = Version
			return
		}
		info, ok := debug.ReadBuildInfo()
		if !ok {
			resolved = "dev"
			return
		}
		var rev string
		var dirty bool
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				dirty = s.Value == "true"
			}
		}
		if len(rev) > 7 {
			rev = rev[:7]
		}
		if rev == "" {
			resolved = "dev"
			return
		}
		if dirty {
			resolved = "v3-" + rev + "-dirty"
			return
		}
		resolved = "v3-" + rev
	})
	return resolved
}
