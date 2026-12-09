// SPDX-License-Identifier: AGPL-3.0-or-later

package upstream

import (
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// maxPropfindBody caps the multistatus body the client will parse.
const maxPropfindBody = 8 << 20

// The request body is fixed; nothing from the caller is ever forwarded.
const propfindBody = `<?xml version="1.0" encoding="utf-8"?>` +
	`<D:propfind xmlns:D="DAV:"><D:prop><D:resourcetype/><D:getcontentlength/>` +
	`<D:getlastmodified/><D:getetag/><D:getcontenttype/></D:prop></D:propfind>`

// Entry describes one file or directory.
type Entry struct {
	Path    string // path relative to the configured upstream URL, "/" for the root
	IsDir   bool
	Size    int64
	ModTime time.Time
	ETag    string

	// ContentType is what the upstream reports for a file; empty for a directory
	// or when it reports none.
	ContentType string
}

type multistatus struct {
	Responses []davResponse `xml:"DAV: response"`
}

type davResponse struct {
	Href     string        `xml:"DAV: href"`
	Propstat []davPropstat `xml:"DAV: propstat"`
}

type davPropstat struct {
	Status string  `xml:"DAV: status"`
	Prop   davProp `xml:"DAV: prop"`
}

type davProp struct {
	ResourceType struct {
		Collection *struct{} `xml:"DAV: collection"`
	} `xml:"DAV: resourcetype"`
	Length   string `xml:"DAV: getcontentlength"`
	Modified string `xml:"DAV: getlastmodified"`
	ETag     string `xml:"DAV: getetag"`
	Type     string `xml:"DAV: getcontenttype"`
}

// Stat describes p (PROPFIND, Depth 0).
func (c *Client) Stat(ctx context.Context, p string, opts ...CallOption) (Entry, error) {
	es, err := c.propfind(ctx, p, "0", opts)
	if err != nil {
		return Entry{}, err
	}
	for _, e := range es {
		if e.Path == p {
			return e, nil
		}
	}
	return Entry{}, &Error{Kind: KindMalformed, Method: "PROPFIND", Err: io.ErrUnexpectedEOF}
}

// List returns the children of p (PROPFIND, Depth 1), excluding p itself.
func (c *Client) List(ctx context.Context, p string, opts ...CallOption) ([]Entry, error) {
	es, err := c.propfind(ctx, p, "1", opts)
	if err != nil {
		return nil, err
	}
	out := es[:0]
	for _, e := range es {
		if e.Path != p {
			out = append(out, e)
		}
	}
	return out, nil
}

func (c *Client) propfind(ctx context.Context, p, depth string, opts []CallOption) ([]Entry, error) {
	if err := validatePath(p); err != nil {
		return nil, err
	}
	s, err := c.newSpec("PROPFIND", p, opts)
	if err != nil {
		return nil, err
	}
	s.hdr.Set("Depth", depth)
	s.hdr.Set("Content-Type", "application/xml; charset=utf-8")
	s.body, s.length = strings.NewReader(propfindBody), int64(len(propfindBody))
	s.exact = http.StatusMultiStatus
	s.pol.notFound = true

	resp, cancel, err := c.exec(ctx, s)
	if err != nil {
		return nil, err
	}
	defer cancel(nil)
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxPropfindBody+1))
	if err != nil {
		ue := classify(ctx, context.Cause(ctx), err)
		ue.Method = "PROPFIND"
		return nil, ue
	}
	if len(raw) > maxPropfindBody {
		return nil, &Error{Kind: KindMalformed, Method: "PROPFIND", Err: io.ErrShortBuffer}
	}
	var ms multistatus
	if err := xml.Unmarshal(raw, &ms); err != nil {
		return nil, &Error{Kind: KindMalformed, Method: "PROPFIND", Err: err}
	}
	out := make([]Entry, 0, len(ms.Responses))
	for _, r := range ms.Responses {
		e, ok := c.entry(r)
		if !ok {
			return nil, &Error{Kind: KindMalformed, Method: "PROPFIND", Err: io.ErrUnexpectedEOF}
		}
		out = append(out, e)
	}
	return out, nil
}

// entry converts one response; ok is false when the href is not under the
// configured upstream path or no propstat reports success.
func (c *Client) entry(r davResponse) (Entry, bool) {
	u, err := url.Parse(r.Href)
	if err != nil || !strings.HasPrefix(u.Path, c.base.Path) {
		return Entry{}, false
	}
	rel := u.Path[len(c.base.Path):]
	if rel != "" && rel[0] != '/' {
		return Entry{}, false
	}
	if rel = strings.TrimRight(rel, "/"); rel == "" {
		rel = "/"
	}
	e := Entry{Path: rel}
	usable := false
	for _, ps := range r.Propstat {
		if ps.Status != "" && !strings.Contains(ps.Status, " 200") {
			continue
		}
		e.IsDir = ps.Prop.ResourceType.Collection != nil
		e.Size, _ = strconv.ParseInt(strings.TrimSpace(ps.Prop.Length), 10, 64)
		if t, err := http.ParseTime(strings.TrimSpace(ps.Prop.Modified)); err == nil {
			e.ModTime = t
		}
		e.ETag = strings.TrimSpace(ps.Prop.ETag)
		if !e.IsDir {
			e.ContentType = strings.TrimSpace(ps.Prop.Type)
		}
		usable = true
		break
	}
	return e, usable
}
