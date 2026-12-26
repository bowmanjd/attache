package voice

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAnnouncerFIFOOrderingAndPerSatelliteConcurrency(t *testing.T) {
	var (
		mu             sync.Mutex
		orderBySat     = map[string][]string{}
		activeBySat    = map[string]int{}
		maxActiveBySat = map[string]int{}
		seenQuery      []string
		seenPreann     []bool
	)
	sat1Started := make(chan struct{}, 1)
	sat2Done := make(chan struct{}, 1)
	releaseSat1 := make(chan struct{})
	allDone := make(chan struct{})
	var totalCalls atomic.Int32

	haSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/services/assist_satellite/announce" {
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			return
		}
		var body struct {
			EntityID    string `json:"entity_id"`
			Message     string `json:"message"`
			Preannounce bool   `json:"preannounce"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		mu.Lock()
		seenQuery = append(seenQuery, r.URL.RawQuery)
		seenPreann = append(seenPreann, body.Preannounce)
		activeBySat[body.EntityID]++
		if activeBySat[body.EntityID] > maxActiveBySat[body.EntityID] {
			maxActiveBySat[body.EntityID] = activeBySat[body.EntityID]
		}
		orderBySat[body.EntityID] = append(orderBySat[body.EntityID], body.Message)
		mu.Unlock()

		// Block the first announcement on sat-1 until sat-2 finishes, proving
		// per-satellite FIFO serialization does not stall other satellites.
		if body.EntityID == "assist_satellite.kitchen" && body.Message == "first" {
			select {
			case sat1Started <- struct{}{}:
			default:
			}
			<-releaseSat1
		} else {
			time.Sleep(15 * time.Millisecond)
		}

		mu.Lock()
		activeBySat[body.EntityID]--
		mu.Unlock()

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))

		if body.EntityID == "assist_satellite.office" {
			select {
			case sat2Done <- struct{}{}:
			default:
			}
		}
		if totalCalls.Add(1) == 4 {
			close(allDone)
		}
	}))
	defer haSrv.Close()

	ann := NewAnnouncer(AnnouncerConfig{
		HomeAssistantURL: haSrv.URL,
		RequestTimeout:   5 * time.Second,
		BusyRetryDelay:   10 * time.Millisecond,
	})
	defer ann.Close()

	ann.Announce("assist_satellite.kitchen", "first")
	ann.Announce("assist_satellite.kitchen", "second")
	ann.Announce("assist_satellite.kitchen", "third")

	select {
	case <-sat1Started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first kitchen announcement to start")
	}

	ann.Announce("assist_satellite.office", "office-msg")
	select {
	case <-sat2Done:
	case <-time.After(2 * time.Second):
		t.Fatal("office satellite was blocked by kitchen satellite")
	}

	close(releaseSat1)

	select {
	case <-allDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for all announcements to finish")
	}

	mu.Lock()
	defer mu.Unlock()
	wantKitchen := []string{"first", "second", "third"}
	if !slices.Equal(orderBySat["assist_satellite.kitchen"], wantKitchen) {
		t.Fatalf("kitchen FIFO order mismatch: got %#v, want %#v", orderBySat["assist_satellite.kitchen"], wantKitchen)
	}
	if maxActiveBySat["assist_satellite.kitchen"] != 1 {
		t.Fatalf("expected max concurrency 1 on kitchen satellite, got %d", maxActiveBySat["assist_satellite.kitchen"])
	}
	for _, q := range seenQuery {
		if strings.Contains(q, "return_response") {
			t.Fatalf("assist_satellite/announce must never pass ?return_response, got query %q", q)
		}
	}
	for _, p := range seenPreann {
		if !p {
			t.Fatal("expected preannounce: true on announce payload")
		}
	}
}

func TestAnnouncerReloadsOblivigateTokenOn401And407(t *testing.T) {
	for _, rejectCode := range []int{http.StatusUnauthorized, http.StatusProxyAuthRequired} {
		name := "http_401"
		if rejectCode == http.StatusProxyAuthRequired {
			name = "http_407"
		}
		t.Run(name, func(t *testing.T) {
			tokenFile := filepath.Join(t.TempDir(), "attache-gateway")
			if err := os.WriteFile(tokenFile, []byte("stale-token\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			var (
				mu         sync.Mutex
				seenTokens []string
				done       = make(chan struct{}, 1)
			)

			// Mock oblivigate forward proxy validating Proxy-Authorization Basic credentials.
			proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				tok := extractProxyToken(r.Header.Get("Proxy-Authorization"))
				mu.Lock()
				seenTokens = append(seenTokens, tok)
				mu.Unlock()

				if tok != "rotated-token" {
					// Simulate oblivigate rotating the token file right before rejecting the stale token.
					_ = os.WriteFile(tokenFile, []byte("rotated-token\n"), 0o600)
					w.WriteHeader(rejectCode)
					return
				}
				if r.URL.Path != "/api/services/assist_satellite/announce" {
					http.Error(w, "bad path", http.StatusNotFound)
					return
				}
				if strings.Contains(r.URL.RawQuery, "return_response") {
					http.Error(w, "return_response forbidden", http.StatusBadRequest)
					return
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`[]`))
				select {
				case done <- struct{}{}:
				default:
				}
			}))
			defer proxySrv.Close()

			ann := NewAnnouncer(AnnouncerConfig{
				HomeAssistantURL:   "http://ha.example.test",
				DefaultSatelliteID: "assist_satellite.kitchen",
				ProxyURL:           proxySrv.URL,
				ProxyTokenFile:     tokenFile,
				RequestTimeout:     5 * time.Second,
			})
			defer ann.Close()

			// Empty satellite ID should fall back to DefaultSatelliteID.
			ann.Announce("", "Dinner is ready.")

			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for retried announcement to succeed")
			}

			mu.Lock()
			defer mu.Unlock()
			want := []string{"stale-token", "rotated-token"}
			if !slices.Equal(seenTokens, want) {
				t.Fatalf("proxy tokens mismatch: got %#v, want %#v", seenTokens, want)
			}
		})
	}
}

func TestAnnouncerRetriesBrieflyOnHTTP500SatelliteBusy(t *testing.T) {
	var attempts atomic.Int32
	done := make(chan struct{}, 1)

	haSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			http.Error(w, "SatelliteBusyError", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
		select {
		case done <- struct{}{}:
		default:
		}
	}))
	defer haSrv.Close()

	ann := NewAnnouncer(AnnouncerConfig{
		HomeAssistantURL: haSrv.URL,
		RequestTimeout:   5 * time.Second,
		BusyRetryDelay:   10 * time.Millisecond,
		MaxBusyRetries:   2,
	})
	defer ann.Close()

	ann.Announce("assist_satellite.kitchen", "Laundry is finished.")

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for HTTP 500 busy retry to succeed")
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("expected 2 attempts, got %d", got)
	}
}

func extractProxyToken(header string) string {
	raw, ok := strings.CutPrefix(header, "Basic ")
	if !ok {
		return ""
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	_, pass, ok := strings.Cut(string(decoded), ":")
	if !ok {
		return ""
	}
	return pass
}
