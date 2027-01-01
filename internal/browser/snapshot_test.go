package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/bowmanjd/attache/internal/config"
)

// camofoxPart splits a page as windowSnapshot in Camofox does.
func camofoxPart(page []uint16, offset int) map[string]any {
	const limit, tail = 80000, 5000
	total := len(page)
	if total <= limit {
		return map[string]any{"snapshot": string(utf16.Decode(page)), "totalChars": total}
	}
	offset = min(offset, total-tail)
	end := offset + limit - tail - 200
	part := map[string]any{"truncated": true, "totalChars": total, "hasMore": end < total-tail}
	marker := "\n"
	if end < total-tail {
		marker = fmt.Sprintf("\n[... truncated at char %d of %d. ...]\n", end, total)
		part["nextOffset"] = end
	}
	part["snapshot"] = string(utf16.Decode(page[offset:min(end, total)])) + marker + string(utf16.Decode(page[total-tail:]))
	return part
}

func TestFullSnapshotJoinsTheParts(t *testing.T) {
	var all strings.Builder
	for i := range 20000 {
		fmt.Fprintf(&all, "- link \"Café %d\" [e%d]\n", i, i)
	}
	everything := utf16.Encode([]rune(all.String()))
	// These lengths fall on either side of each place where the parts divide.
	for _, n := range []int{100, 79999, 80000, 80001, 84799, 84800, 149600, 154599, 154600, 154601, 300000} {
		page := everything[:n]
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
			_ = json.NewEncoder(w).Encode(camofoxPart(page, offset))
		}))
		got, err := newCamofoxClient(nil).FullSnapshot(context.Background(), config.BrowserProfileConfig{RestURL: srv.URL}, "tab")
		srv.Close()
		if want := string(utf16.Decode(page)); err != nil || got.Snapshot != want {
			t.Errorf("page of %d: got %d characters, %v", n, len(utf16.Encode([]rune(got.Snapshot))), err)
		}
	}
}
