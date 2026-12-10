// SPDX-License-Identifier: AGPL-3.0-or-later

package router_test

import (
	"context"
	"io"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cforqol/storageplane/internal/router"
	"github.com/cforqol/storageplane/internal/upstream"
)

// memBackend is a small in-memory store that behaves like rclone's WebDAV
// front where it matters here: PUT needs an existing parent (409 otherwise),
// MKCOL of an existing directory is refused with 405, MOVE trusts nobody. It
// records every operation so tests can assert what reached the upstream.
type memBackend struct {
	mu      sync.Mutex
	files   map[string]string
	dirs    map[string]bool
	ops     []string
	moveOpt int   // number of call options the last Move received
	getErr  error // returned by Get, for status pass-through tests
	ctype   string
	mtime   time.Time
}

func newMem(dirs []string, files map[string]string) *memBackend {
	m := &memBackend{files: map[string]string{}, dirs: map[string]bool{"/": true}}
	for _, d := range dirs {
		m.dirs[d] = true
	}
	for p, c := range files {
		m.files[p] = c
	}
	return m
}

func (m *memBackend) log(op string) { m.ops = append(m.ops, op) }

func (m *memBackend) opsString() string { return strings.Join(m.ops, ";") }

func notFound() error { return &upstream.Error{Kind: upstream.KindNotFound, Status: 404} }

func status(code int) error { return &upstream.Error{Kind: upstream.KindStatus, Status: code} }

func (m *memBackend) Stat(_ context.Context, p string, _ ...upstream.CallOption) (upstream.Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.log("stat " + p)
	if m.dirs[p] {
		return upstream.Entry{Path: p, IsDir: true}, nil
	}
	if c, ok := m.files[p]; ok {
		return upstream.Entry{Path: p, Size: int64(len(c)), ContentType: m.ctype, ModTime: m.mtime}, nil
	}
	return upstream.Entry{}, notFound()
}

func (m *memBackend) List(_ context.Context, p string, _ ...upstream.CallOption) ([]upstream.Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.log("list " + p)
	var out []upstream.Entry
	for f, c := range m.files {
		if path.Dir(f) == p {
			out = append(out, upstream.Entry{Path: f, Size: int64(len(c)), ContentType: m.ctype})
		}
	}
	for d := range m.dirs {
		if d != "/" && path.Dir(d) == p {
			out = append(out, upstream.Entry{Path: d, IsDir: true})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func (m *memBackend) Get(_ context.Context, p string, _ *upstream.ByteRange, _ ...upstream.CallOption) (*upstream.Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.log("get " + p)
	if m.getErr != nil {
		return nil, m.getErr
	}
	c, ok := m.files[p]
	if !ok {
		return nil, notFound()
	}
	return &upstream.Object{Body: io.NopCloser(strings.NewReader(c)), Status: 200, Size: int64(len(c)), ModTime: m.mtime}, nil
}

func (m *memBackend) Put(_ context.Context, p string, body io.Reader, _ int64, _ ...upstream.CallOption) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.log("put " + p)
	b, err := io.ReadAll(body)
	if err != nil {
		return &upstream.Error{Kind: upstream.KindConnection, Err: err}
	}
	if !m.dirs[path.Dir(p)] {
		return status(409)
	}
	m.files[p] = string(b)
	return nil
}

func (m *memBackend) Mkdir(_ context.Context, p string, _ ...upstream.CallOption) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.log("mkdir " + p)
	if _, isFile := m.files[p]; m.dirs[p] || isFile {
		return status(405)
	}
	if !m.dirs[path.Dir(p)] {
		return status(409)
	}
	m.dirs[p] = true
	return nil
}

func (m *memBackend) Delete(_ context.Context, p string, _ ...upstream.CallOption) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.log("rm " + p)
	delete(m.files, p)
	delete(m.dirs, p)
	return nil
}

func (m *memBackend) Move(_ context.Context, src, dst string, overwrite bool, opts ...upstream.CallOption) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.log("mv " + src + " " + dst)
	m.moveOpt = len(opts)
	_, fileDst := m.files[dst]
	if (fileDst || m.dirs[dst]) && !overwrite {
		return &upstream.Error{Kind: upstream.KindConflict, Status: 412}
	}
	if c, ok := m.files[src]; ok {
		delete(m.files, src)
		m.files[dst] = c
	} else {
		delete(m.dirs, src)
		m.dirs[dst] = true
	}
	return nil
}

var _ router.Backend = (*memBackend)(nil)
