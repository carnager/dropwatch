package server

import (
	"encoding/json"
	"slices"
	"testing"

	"dropwatch/internal/model"
)

func TestMissingTypesSettingEndToEnd(t *testing.T) {
	st := syncStore(t)
	s := New(st, nil, "test")
	c := &client{t: t, handler: s.Handler()}
	if rec := c.do("POST", "/api/auth/setup", `{"password":"correct horse"}`); rec.Code != 200 {
		t.Fatal(rec.Body)
	}

	if err := st.UpsertArtist(model.Artist{ID: "boc", Name: "Boards of Canada"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveReleaseGroups("boc", []model.ReleaseGroup{
		{ID: "rg-alb1", MBID: "rg-alb1", ArtistID: "boc", Title: "Geogaddi", NormTitle: "geogaddi", PrimaryType: "Album", State: model.StateOwned, Sources: []string{"musicbrainz"}},
		{ID: "rg-alb2", MBID: "rg-alb2", ArtistID: "boc", Title: "Music Has the Right", NormTitle: "music has the right", PrimaryType: "Album", Sources: []string{"musicbrainz"}},
		{ID: "rg-ep", MBID: "rg-ep", ArtistID: "boc", Title: "Twoism", NormTitle: "twoism", PrimaryType: "EP", Sources: []string{"musicbrainz"}},
		{ID: "rg-sgl", MBID: "rg-sgl", ArtistID: "boc", Title: "Aquarius", NormTitle: "aquarius", PrimaryType: "Single", Sources: []string{"musicbrainz"}},
		{ID: "rg-live", MBID: "rg-live", ArtistID: "boc", Title: "Live", NormTitle: "live", PrimaryType: "Album", SecondaryTypes: []string{"Live"}, Sources: []string{"musicbrainz"}},
	}); err != nil {
		t.Fatal(err)
	}

	getMissing := func() (int, []string) {
		t.Helper()
		var artistsResp struct {
			Artists []model.ArtistSummary `json:"artists"`
		}
		rec := c.do("GET", "/api/artists", "")
		if rec.Code != 200 {
			t.Fatalf("GET /api/artists: %d %s", rec.Code, rec.Body)
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &artistsResp); err != nil {
			t.Fatal(err)
		}
		var relResp struct {
			Releases []model.ReleaseGroup `json:"releases"`
		}
		rec = c.do("GET", "/api/artists/boc/releases?missing=only", "")
		if rec.Code != 200 {
			t.Fatalf("GET /api/artists/boc/releases: %d %s", rec.Code, rec.Body)
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &relResp); err != nil {
			t.Fatal(err)
		}
		ids := make([]string, len(relResp.Releases))
		for i, r := range relResp.Releases {
			ids[i] = r.ID
		}
		slices.Sort(ids)
		return artistsResp.Artists[0].Missing, ids
	}

	// Default: Album + EP.
	if miss, ids := getMissing(); miss != 2 || !slices.Equal(ids, []string{"rg-alb2", "rg-ep"}) {
		t.Fatalf("default: missing=%d ids=%v", miss, ids)
	}

	// Empty list rejected.
	if rec := c.do("PUT", "/api/settings", `{"missing":{"types":[]}}`, csrfHeader, "1"); rec.Code != 400 {
		t.Fatalf("expected 400 for empty missing types, got %d %s", rec.Code, rec.Body)
	}

	// Album only: EPs and Singles no longer count as missing.
	if rec := c.do("PUT", "/api/settings", `{"missing":{"types":["Album"]}}`, csrfHeader, "1"); rec.Code != 200 {
		t.Fatalf("PUT settings Album: %d %s", rec.Code, rec.Body)
	}
	var cfgResp struct {
		MissingTypes []string `json:"missingTypes"`
	}
	if err := json.Unmarshal(c.do("GET", "/api/config", "").Body.Bytes(), &cfgResp); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfgResp.MissingTypes, []string{"Album"}) {
		t.Fatalf("/api/config missingTypes = %v", cfgResp.MissingTypes)
	}
	if miss, ids := getMissing(); miss != 1 || !slices.Equal(ids, []string{"rg-alb2"}) {
		t.Fatalf("Album only: missing=%d ids=%v", miss, ids)
	}

	// Sync reports missing according to setting too.
	job := &mpdJob{Running: true}
	s.runSyncArtists(job, []syncArtist{{Name: "Boards of Canada", Albums: []syncAlbum{{Title: "Geogaddi"}}}}, true)
	if job.Missing != 1 {
		t.Fatalf("sync job.Missing with Album only = %d, want 1", job.Missing)
	}

	// Album + EP + Single: Singles count as missing too.
	if rec := c.do("PUT", "/api/settings", `{"missing":{"types":["Album","EP","Single"]}}`, csrfHeader, "1"); rec.Code != 200 {
		t.Fatalf("PUT settings Album+EP+Single: %d %s", rec.Code, rec.Body)
	}
	if miss, ids := getMissing(); miss != 3 || !slices.Equal(ids, []string{"rg-alb2", "rg-ep", "rg-sgl"}) {
		t.Fatalf("Album+EP+Single: missing=%d ids=%v", miss, ids)
	}
	job2 := &mpdJob{Running: true}
	s.runSyncArtists(job2, []syncArtist{{Name: "Boards of Canada", Albums: []syncAlbum{{Title: "Geogaddi"}}}}, true)
	if job2.Missing != 3 {
		t.Fatalf("sync job.Missing with Album+EP+Single = %d, want 3", job2.Missing)
	}
}
