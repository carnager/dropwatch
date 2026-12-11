package subsonic

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestErrorsDoNotLeakCredentials(t *testing.T) {
	err := New("http://127.0.0.1:1", "someone", "hunter2").Ping(context.Background())
	if err == nil {
		t.Fatal("expected a connection error")
	}
	for _, leak := range []string{"t=", "s=", "u=someone", "hunter2", "rest/ping?"} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("error leaks %q: %v", leak, err)
		}
	}
}

func TestLibraryFetchesConcurrentlyAndPreservesOrder(t *testing.T) {
	const total = 16
	var inFlight, maxInFlight atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/getArtists":
			var list []map[string]string
			for i := range total {
				list = append(list, map[string]string{"id": fmt.Sprintf("a-%d", i), "name": fmt.Sprintf("Artist %02d", i)})
			}
			json.NewEncoder(w).Encode(map[string]any{
				"subsonic-response": map[string]any{
					"status":  "ok",
					"artists": map[string]any{"index": []map[string]any{{"artist": list}}},
				},
			})
		case "/rest/getArtist":
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
			inFlight.Add(-1)
			id := r.URL.Query().Get("id")
			json.NewEncoder(w).Encode(map[string]any{
				"subsonic-response": map[string]any{
					"status": "ok",
					"artist": map[string]any{"album": []map[string]string{{"name": "Album " + id, "musicBrainzId": "mb-" + id}}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var lastDone, lastTotal int
	artists, err := New(srv.URL, "u", "p").Library(context.Background(), func(done, tot int) {
		lastDone, lastTotal = done, tot
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(artists) != total || lastDone != total || lastTotal != total {
		t.Fatalf("got %d artists, progress %d/%d", len(artists), lastDone, lastTotal)
	}
	for i, a := range artists {
		wantName := fmt.Sprintf("Artist %02d", i)
		wantAlbum := fmt.Sprintf("Album a-%d", i)
		if a.Name != wantName || len(a.Albums) != 1 || a.Albums[0].Title != wantAlbum {
			t.Fatalf("artist[%d] = %+v", i, a)
		}
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("expected concurrent fetches, max in-flight was %d", maxInFlight.Load())
	}
}
