// SPDX-License-Identifier: AGPL-3.0-or-later

package upstream_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/cforqol/storageplane/internal/upstream"
)

// entryWithType is entry() plus a getcontenttype property.
func entryWithType(href string, size int, ctype string) string {
	return fmt.Sprintf(`<D:response><D:href>%s</D:href><D:propstat><D:prop><D:resourcetype></D:resourcetype>`+
		`<D:getcontentlength>%d</D:getcontentlength><D:getcontenttype>%s</D:getcontenttype>`+
		`</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`, href, size, ctype)
}

// stat and ls report the content type the upstream gives, and ask for it.
func TestStatAndListCarryTheContentType(t *testing.T) {
	var recs []rec
	var mu sync.Mutex
	e := start(t, "", recorder(&recs, &mu, func(w http.ResponseWriter, _ *http.Request) {
		write207(w, multistatus(entryWithType("/a.txt", 3, "text/plain; charset=utf-8"), entry("/d/", true, 0, `"e"`)))
	}))
	c := e.client(t)
	got, err := c.Stat(context.Background(), "/a.txt")
	if err != nil || got.ContentType != "text/plain; charset=utf-8" {
		t.Fatalf("stat: %+v, %v", got, err)
	}
	es, err := c.List(context.Background(), "/")
	if err != nil || len(es) == 0 || es[0].ContentType != "text/plain; charset=utf-8" {
		t.Fatalf("list: %+v, %v", es, err)
	}
	for _, en := range es {
		if en.IsDir && en.ContentType != "" {
			t.Errorf("a directory has no content type: %+v", en)
		}
	}
	if !strings.Contains(recs[0].body, "getcontenttype") {
		t.Errorf("PROPFIND does not ask for getcontenttype: %s", recs[0].body)
	}
}

// An upstream 416 on a ranged GET is the one status that is passed through: it
// is the client's range that is wrong, not the gateway's upstream.
func TestGetPassesRangeNotSatisfiableThrough(t *testing.T) {
	e := start(t, "", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
	})
	_, err := e.client(t).Get(context.Background(), "/f", &upstream.ByteRange{Start: 100, End: -1})
	var ue *upstream.Error
	if !errors.As(err, &ue) || ue.Kind != upstream.KindRange || !errors.Is(err, upstream.ErrRange) || ue.Status != 416 {
		t.Fatalf("err = %v", err)
	}
	if upstream.Retryable(err) {
		t.Error("a wrong range is not retryable")
	}
	if upstream.KindRange.String() != "range" {
		t.Errorf("String = %q", upstream.KindRange.String())
	}
}

// 416 on any other call stays an uninterpreted status.
func TestRangeKindOnlyForGet(t *testing.T) {
	e := start(t, "", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusRequestedRangeNotSatisfiable) })
	err := e.client(t).Mkdir(context.Background(), "/d")
	var ue *upstream.Error
	if !errors.As(err, &ue) || ue.Kind != upstream.KindStatus {
		t.Fatalf("err = %v", err)
	}
}
