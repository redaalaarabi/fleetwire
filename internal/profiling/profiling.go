// Package profiling serves the Go runtime profiles for the bridge and ingest.
//
// It is a package of its own because importing net/http/pprof also registers
// the handlers, the command line included, on http.DefaultServeMux. Only the
// binaries that may serve profiles import it, so no other one carries them.
package profiling

import (
	"net/http"
	"net/http/pprof"
)

// Handler serves the profiles under /debug/pprof/, for the admin listener.
// It leaves out /debug/pprof/cmdline, which would hand out the process's
// arguments, where a password may be.
func Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /debug/pprof/{$}", pprof.Index)
	mux.HandleFunc("GET /debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("GET /debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("GET /debug/pprof/trace", pprof.Trace)
	// The named profiles (heap, goroutine, allocs, block, mutex and
	// threadcreate) are served by pprof.Index from their own paths.
	mux.HandleFunc("GET /debug/pprof/{name}", pprof.Index)
	return mux
}
