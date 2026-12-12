package store

import (
	"path/filepath"
	"testing"

	"dropwatch/internal/model"
)

func TestArtistsMissingTypes(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if err := st.UpsertArtist(model.Artist{ID: "a1", Name: "Boards of Canada"}); err != nil {
		t.Fatal(err)
	}
	groups := []model.ReleaseGroup{
		{ID: "alb-owned", ArtistID: "a1", Title: "Geogaddi", NormTitle: "geogaddi", PrimaryType: "Album", State: model.StateOwned},
		{ID: "alb-miss", ArtistID: "a1", Title: "Campfire Headphase", NormTitle: "campfire headphase", PrimaryType: "Album"},
		{ID: "ep-miss", ArtistID: "a1", Title: "Twoism", NormTitle: "twoism", PrimaryType: "EP"},
		{ID: "ep-owned", ArtistID: "a1", Title: "Hi Scores", NormTitle: "hi scores", PrimaryType: "EP", State: model.StateOwned},
		{ID: "sgl-miss", ArtistID: "a1", Title: "Roygbiv", NormTitle: "roygbiv", PrimaryType: "Single"},
		{ID: "live-miss", ArtistID: "a1", Title: "Live at Warp", NormTitle: "live at warp", PrimaryType: "Album", SecondaryTypes: []string{"Live"}},
		{ID: "live-owned", ArtistID: "a1", Title: "Peel Session", NormTitle: "peel session", PrimaryType: "Album", SecondaryTypes: []string{"Live"}, State: model.StateOwned},
	}
	if err := st.SaveReleaseGroups("a1", groups); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		types []string
		total int
		owned int
		miss  int
	}{
		// Owned items (alb-owned, ep-owned, live-owned = 3) always count in Total & Owned.
		{"default Album+EP", nil, 5, 3, 2},
		{"Album only", []string{"Album"}, 4, 3, 1},
		{"Album+EP+Single", []string{"Album", "EP", "Single"}, 6, 3, 3},
		{"Single only", []string{"Single"}, 4, 3, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			artists, err := st.Artists(tc.types...)
			if err != nil {
				t.Fatal(err)
			}
			if len(artists) != 1 {
				t.Fatalf("len(artists) = %d", len(artists))
			}
			got := artists[0]
			if got.Total != tc.total || got.Owned != tc.owned || got.Missing != tc.miss {
				t.Fatalf("got total=%d owned=%d missing=%d, want %d/%d/%d",
					got.Total, got.Owned, got.Missing, tc.total, tc.owned, tc.miss)
			}
		})
	}
}
