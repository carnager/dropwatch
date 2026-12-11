package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dropwatch/internal/model"
	"dropwatch/internal/store"
	"dropwatch/internal/watch"
)

func TestDumpSettingsAndCachedArtist(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	watcher, err := watch.New(st, t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.Close()
	s := New(st, nil, "test") // A live API call would fail this test.
	s.SetWatcher(watcher)
	s.maxAge = -time.Hour
	handler := s.Handler()
	token, err := st.NewAPIToken()
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		handler.ServeHTTP(response, req)
		return response
	}
	for _, invalid := range []string{
		`{"enabled":true,"days":[],"time":"04:00","timezone":"UTC"}`,
		`{"enabled":true,"days":[0],"time":"04:00","timezone":"invalid"}`,
		`{"enabled":true,"days":[0],"time":"04:00","timezone":"UTC","typo":true}`,
		`{"enabled":true,"days":[0],"time":"04:00","timezone":"UTC"} {}`,
	} {
		if response := request(http.MethodPut, "/api/dumps/schedule", invalid); response.Code != http.StatusBadRequest {
			t.Fatalf("invalid settings accepted: %d %s", response.Code, response.Body)
		}
	}
	valid := `{"enabled":true,"days":[0,4],"time":"04:00","timezone":"Europe/Berlin"}`
	if response := request(http.MethodPut, "/api/dumps/schedule", valid); response.Code != http.StatusOK {
		t.Fatalf("save settings: %d %s", response.Code, response.Body)
	}
	response := request(http.MethodGet, "/api/dumps", "")
	var view watch.View
	if err := json.Unmarshal(response.Body.Bytes(), &view); err != nil || !view.Schedule.Enabled || view.Schedule.Timezone != "Europe/Berlin" || !view.NextRun.After(time.Now()) {
		t.Fatalf("schedule round trip: %s %v", response.Body, err)
	}
	if err := st.UpsertArtist(model.Artist{ID: "artist", Name: "Artist"}); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyDump(context.Background(), map[string]bool{"artist": true}, map[string][]model.ReleaseGroup{
		"artist": {{ID: "album", MBID: "album", Title: "Album", PrimaryType: "Album"}},
	}, time.Now(), time.UTC); err != nil {
		t.Fatal(err)
	}
	response = request(http.MethodGet, "/api/artists/artist/releases", "")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"title":"Album"`) {
		t.Fatalf("dump cache not served: %d %s", response.Code, response.Body)
	}
	response = request(http.MethodGet, "/api/notifications", "")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"notifications":[]`) {
		t.Fatalf("notification baseline: %d %s", response.Code, response.Body)
	}
}

func TestNotificationReadAndUnreadEndpoints(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := New(st, nil, "test")
	handler := s.Handler()
	token, err := st.NewAPIToken()
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path string) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		handler.ServeHTTP(response, req)
		return response
	}
	if err := st.UpsertArtist(model.Artist{ID: "artist", Name: "Artist"}); err != nil {
		t.Fatal(err)
	}
	today := time.Now().UTC().Format("2006-01-02")
	if err := st.ApplyDump(context.Background(), map[string]bool{"artist": true}, map[string][]model.ReleaseGroup{
		"artist": {{ID: "album", MBID: "album", Title: "Fresh Drop", PrimaryType: "Album", FirstReleaseDate: today}},
	}, time.Now(), time.UTC); err != nil {
		t.Fatal(err)
	}
	resp := request(http.MethodGet, "/api/notifications")
	if resp.Code != http.StatusOK {
		t.Fatalf("get notifications: %d %s", resp.Code, resp.Body)
	}
	var payload struct {
		Notifications []model.ReleaseNotification `json:"notifications"`
		Unread        int                         `json:"unread"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &payload); err != nil || len(payload.Notifications) != 1 || payload.Unread != 1 {
		t.Fatalf("unexpected notifications: %s %v", resp.Body, err)
	}
	id := payload.Notifications[0].ID
	if resp := request(http.MethodPost, "/api/notifications/"+strings.TrimSpace(jsonNumber(id))+"/read"); resp.Code != http.StatusOK {
		t.Fatalf("mark read: %d %s", resp.Code, resp.Body)
	}
	if resp := request(http.MethodPost, "/api/notifications/"+strings.TrimSpace(jsonNumber(id))+"/unread"); resp.Code != http.StatusOK {
		t.Fatalf("mark unread: %d %s", resp.Code, resp.Body)
	}
	if resp := request(http.MethodPost, "/api/notifications/999999/unread"); resp.Code != http.StatusNotFound {
		t.Fatalf("unknown id unread: %d %s", resp.Code, resp.Body)
	}
	resp = request(http.MethodGet, "/api/notifications")
	if err := json.Unmarshal(resp.Body.Bytes(), &payload); err != nil || payload.Unread != 1 || !payload.Notifications[0].Unread {
		t.Fatalf("expected unread restored: %s %v", resp.Body, err)
	}
	if resp := request(http.MethodGet, "/api/notifications?types=Upcoming"); resp.Code != http.StatusOK {
		t.Fatalf("types=Upcoming rejected: %d %s", resp.Code, resp.Body)
	}
	if resp := request(http.MethodGet, "/api/notifications?types=Bogus"); resp.Code != http.StatusBadRequest {
		t.Fatalf("invalid type accepted: %d %s", resp.Code, resp.Body)
	}
}

func jsonNumber(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
