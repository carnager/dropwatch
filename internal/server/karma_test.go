package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"dropwatch/internal/karma"
	"dropwatch/internal/model"
)

type fakeKarma struct {
	mu       sync.Mutex
	token    string
	wishes   []karma.Wish
	searches []karma.Search
	fail     bool
	nextID   int64
	nextSID  uint32
}

func (f *fakeKarma) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.token != "" && r.Header.Get("Authorization") != "Bearer "+f.token {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":"missing or wrong token"}`))
		return
	}
	if f.fail {
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(`{"error":"not connected"}`))
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/status":
		w.Write([]byte(`{"version":"0.1.0","username":"rasi","connection":{"state":"connected"}}`))
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/searches":
		var body struct {
			Query string `json:"query"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		f.nextSID++
		s := karma.Search{ID: f.nextSID, Query: body.Query}
		f.searches = append(f.searches, s)
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(s)
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/wishes":
		if f.wishes == nil {
			w.Write([]byte("[]"))
			return
		}
		json.NewEncoder(w).Encode(f.wishes)
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/wishes":
		var body struct {
			Query    string `json:"query"`
			Lossless bool   `json:"lossless"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		for _, existing := range f.wishes {
			if strings.EqualFold(existing.Query, body.Query) {
				w.WriteHeader(http.StatusConflict)
				w.Write([]byte(`{"error":"that's on the wishlist already"}`))
				return
			}
		}
		f.nextID++
		wish := karma.Wish{ID: f.nextID, Query: body.Query, Lossless: body.Lossless}
		f.wishes = append(f.wishes, wish)
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(wish)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeKarma) wishCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.wishes)
}

func TestWishPending(t *testing.T) {
	st := syncStore(t)
	trackArtist(t, st, "artist", "Insomnium")
	fake := &fakeKarma{token: "ktok"}
	srv := httptest.NewServer(fake)
	defer srv.Close()

	s := New(st, nil, "test")
	enabled := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	s.applyConfig(model.Config{Karma: model.KarmaConfig{
		Enabled: true, URL: srv.URL, Token: "ktok", Lossless: true, AutoWish: true,
		Types: []string{"Album", "EP"}, Since: enabled,
	}})

	apply := func(now time.Time, groups ...model.ReleaseGroup) {
		t.Helper()
		if err := st.ApplyDump(context.Background(), map[string]bool{"artist": true},
			map[string][]model.ReleaseGroup{"artist": groups}, now, time.UTC); err != nil {
			t.Fatal(err)
		}
	}
	group := func(id, typ, date string) model.ReleaseGroup {
		return model.ReleaseGroup{ID: id, MBID: id, ArtistID: "artist", Title: id, NormTitle: id, PrimaryType: typ, FirstReleaseDate: date}
	}

	// Baseline before auto-wishlist was enabled: must not be wished.
	apply(time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC), group("Backlog", "Album", "2026-09-15"))

	now := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	apply(now,
		group("Backlog", "Album", "2026-09-15"),
		group("Netherworlds", "Album", "2026-10-04"),
		group("A Single", "Single", "2026-10-04"),
		group("Future Album", "Album", "2026-10-20"),
	)
	if err := s.wishPending(context.Background(), now); err != nil {
		t.Fatal(err)
	}
	if fake.wishCount() != 1 {
		t.Fatalf("wished %d items: %+v", fake.wishCount(), fake.wishes)
	}
	if fake.wishes[0].Query != "Insomnium Netherworlds" || !fake.wishes[0].Lossless {
		t.Fatalf("wish = %+v", fake.wishes[0])
	}
	// Running again does not duplicate.
	if err := s.wishPending(context.Background(), now); err != nil || fake.wishCount() != 1 {
		t.Fatalf("wished twice: %d %v", fake.wishCount(), err)
	}

	// On release day of Future Album, the release-day reminder triggers auto-wishlist.
	releaseDay := time.Date(2026, 10, 20, 1, 0, 0, 0, time.UTC)
	fake.fail = true
	if err := s.wishPending(context.Background(), releaseDay); err == nil {
		t.Fatalf("expected error while Karma unreachable")
	}
	fake.fail = false
	if err := s.wishPending(context.Background(), releaseDay); err != nil {
		t.Fatal(err)
	}
	if fake.wishCount() != 2 || fake.wishes[1].Query != "Insomnium Future Album" {
		t.Fatalf("wishes after release day = %+v", fake.wishes)
	}

	// Pre-existing wish in Karma (409 Conflict) is marked done without error.
	fake.mu.Lock()
	fake.wishes = append(fake.wishes, karma.Wish{ID: 99, Query: "Insomnium Already There", Lossless: true})
	fake.mu.Unlock()
	later := releaseDay.Add(time.Hour)
	apply(later, group("Backlog", "Album", "2026-09-15"), group("Netherworlds", "Album", "2026-10-04"),
		group("A Single", "Single", "2026-10-04"), group("Future Album", "Album", "2026-10-20"),
		group("Already There", "EP", "2026-10-19"))
	if err := s.wishPending(context.Background(), later); err != nil {
		t.Fatalf("conflict should succeed: %v", err)
	}
	pending, err := st.PendingWishes(later, enabled)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending wishes after conflict = %+v, err = %v", pending, err)
	}
}

func TestKarmaHandlers(t *testing.T) {
	st := syncStore(t)
	fake := &fakeKarma{token: "ktok"}
	srv := httptest.NewServer(fake)
	defer srv.Close()

	s := New(st, nil, "test")
	c := &client{t: t, handler: s.Handler()}
	if rec := c.do("POST", "/api/auth/setup", `{"password":"correct horse"}`); rec.Code != http.StatusOK {
		t.Fatal(rec.Body)
	}

	// Disabled initially.
	if rec := c.do("POST", "/api/karma/search", `{"artist":"Low","title":"Hey What"}`, csrfHeader, "1"); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when disabled, got %d %s", rec.Code, rec.Body)
	}

	// Test unsaved config.
	rec := c.do("POST", "/api/karma/test", `{"karma":{"enabled":true,"url":"`+srv.URL+`","token":"ktok","types":["Album"]}}`, csrfHeader, "1")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"username":"rasi"`) {
		t.Fatalf("test karma = %d %s", rec.Code, rec.Body)
	}

	// Save Karma config with separate webUrl.
	rec = c.do("PUT", "/api/settings", `{"karma":{"enabled":true,"url":"`+srv.URL+`","webUrl":"https://karma.example","token":"ktok","lossless":true,"autoWish":false,"types":["Album","EP"]}}`, csrfHeader, "1")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "ktok") {
		t.Fatalf("save karma = %d %s", rec.Code, rec.Body)
	}

	// GET /api/config exposes karma & karmaUrl.
	rec = c.do("GET", "/api/config", "")
	var cfgResp map[string]any
	json.Unmarshal(rec.Body.Bytes(), &cfgResp)
	if cfgResp["karma"] != true || cfgResp["karmaUrl"] != "https://karma.example" {
		t.Fatalf("config = %v", cfgResp)
	}

	// Search returns Karma search URL using webUrl.
	rec = c.do("POST", "/api/karma/search", `{"artist":"Low","title":"Hey What"}`, csrfHeader, "1")
	if rec.Code != http.StatusOK {
		t.Fatalf("search = %d %s", rec.Code, rec.Body)
	}
	var searchResp struct {
		Search karma.Search `json:"search"`
		URL    string       `json:"url"`
	}
	json.Unmarshal(rec.Body.Bytes(), &searchResp)
	if searchResp.Search.ID != 1 || searchResp.Search.Query != "Low Hey What" || searchResp.URL != "https://karma.example/#/search/1" {
		t.Fatalf("searchResp = %+v", searchResp)
	}

	// Add wish uses configured lossless=true.
	rec = c.do("POST", "/api/karma/wish", `{"artist":"Low","title":"Hey What"}`, csrfHeader, "1")
	if rec.Code != http.StatusOK {
		t.Fatalf("wish = %d %s", rec.Code, rec.Body)
	}
	var wishResp struct {
		Wish          karma.Wish `json:"wish"`
		URL           string     `json:"url"`
		AlreadyExists bool       `json:"alreadyExists"`
	}
	json.Unmarshal(rec.Body.Bytes(), &wishResp)
	if wishResp.Wish.ID != 1 || !wishResp.Wish.Lossless || wishResp.AlreadyExists || wishResp.URL != "https://karma.example/#/wishlist/1" {
		t.Fatalf("wishResp = %+v", wishResp)
	}

	// Adding same wish again resolves existing wish ID cleanly.
	rec = c.do("POST", "/api/karma/wish", `{"artist":"Low","title":"Hey What"}`, csrfHeader, "1")
	if rec.Code != http.StatusOK {
		t.Fatalf("duplicate wish = %d %s", rec.Code, rec.Body)
	}
	json.Unmarshal(rec.Body.Bytes(), &wishResp)
	if !wishResp.AlreadyExists || wishResp.Wish.ID != 1 || wishResp.URL != "https://karma.example/#/wishlist/1" {
		t.Fatalf("duplicate wishResp = %+v", wishResp)
	}

	// List wishes.
	rec = c.do("GET", "/api/karma/wishes", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"Low Hey What"`) {
		t.Fatalf("wishes = %d %s", rec.Code, rec.Body)
	}
}
