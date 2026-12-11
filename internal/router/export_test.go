// SPDX-License-Identifier: AGPL-3.0-or-later

package router

import "net/http"

// Exported for the external tests only.
var (
	Retryable  = retryable
	WriteError = writeError
)

// NewWithoutSlots serves only the stat route, registered without the slots
// wrapper, to prove acquire copes with a request that carries no slot holder.
func NewWithoutSlots(opts ...Option) http.Handler {
	h := &handler{remotes: map[string]*remote{}}
	for _, o := range opts {
		o(h)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /r/{remote}/stat", h.stat)
	return mux
}
