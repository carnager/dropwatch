package model

import (
	"slices"
	"testing"
)

func TestNormalizeTitle(t *testing.T) {
	cases := map[string]string{
		"OK Computer":                                "ok computer",
		"OK Computer (Deluxe Edition)":               "ok computer",
		"OK Computer [2017 Remaster]":                "ok computer",
		"In Rainbows (Special Edition) [Bonus Disc]": "in rainbows",
		"Foo EP":                                 "foo",
		"Mellon Collie & The Infinite Sadness":   "mellon collie and the infinite sadness",
		"Mellon Collie and the Infinite Sadness": "mellon collie and the infinite sadness",
		"…And Justice for All":                   "and justice for all",
		"Aaliyah: Edition 2004":                  "aaliyah",
		"One in a Million: Edition 2004":         "one in a million",
		"Use Your Illusion I - Remastered":       "use your illusion i",
		"Operation: Mindcrime":                   "operation mindcrime",
		"Version 2.0":                            "version 2 0",
	}
	for in, want := range cases {
		if got := NormalizeTitle(in); got != want {
			t.Errorf("NormalizeTitle(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNormalizeTitleKeepsDistinctTitles(t *testing.T) {
	a := NormalizeTitle("Amnesiac")
	b := NormalizeTitle("Kid A")
	if a == b {
		t.Errorf("distinct titles collapsed: %q vs %q", a, b)
	}
}

func TestLeadArtistAndGuestCredits(t *testing.T) {
	for name, want := range map[string]string{
		"Dear Reader & Deutsches Filmorchester Babelsberg": "Dear Reader",
		"Chelsea Wolfe, King Dude":                         "Chelsea Wolfe",
		"Wim Kratsborn feat. The Gathering":                "Wim Kratsborn",
		"Sugababes vs. Girls Aloud":                        "Sugababes",
		"Boards of Canada":                                 "",
	} {
		if got := LeadArtist(name); got != want {
			t.Errorf("LeadArtist(%q) = %q, want %q", name, got, want)
		}
	}
	own := NormalizeArtistName("Deutsches Filmorchester Babelsberg")
	for alias, guest := range map[string]bool{
		"dear reader and deutsches filmorchester babelsberg":        true,
		"dota und das filmorchester babelsberg":                     true,
		"deutsches filmorchester babelsberg and steffen kaltschmid": false,
		"filmorchester babelsberg":                                  false,
		own:                                                         false,
	} {
		if got := IsGuestCredit(alias, own); got != guest {
			t.Errorf("IsGuestCredit(%q) = %v", alias, got)
		}
	}
}

func TestNamedAs(t *testing.T) {
	marillion := Artist{Name: "Marillion", SortName: "Marillion", Aliases: []string{"Low Fat Yoghurts"}}
	uematsu := Artist{Name: "植松伸夫", SortName: "Uematsu, Nobuo"}
	for _, c := range []struct {
		a    Artist
		name string
		want bool
	}{
		{marillion, "Low Fat Getting High", false},
		{marillion, "Low Fat Yoghurts", true},
		{marillion, "marillion", true},
		{uematsu, "Nobuo Uematsu", true},
		{Artist{Name: "MO"}, "M.O", false},
		{Artist{Name: "The Ocean"}, "Ocean", true},
	} {
		if got := c.a.NamedAs(c.name); got != c.want {
			t.Errorf("%s NamedAs(%q) = %v", c.a.Name, c.name, got)
		}
	}
}

func TestMissingConfig(t *testing.T) {
	var def Config
	if got := def.Missing.EffectiveTypes(); !slices.Equal(got, []string{"Album", "EP"}) {
		t.Fatalf("default EffectiveTypes = %v", got)
	}
	if err := def.Validate(); err != nil {
		t.Fatalf("default config Validate: %v", err)
	}
	if got := def.Public().Missing.Types; !slices.Equal(got, []string{"Album", "EP"}) {
		t.Fatalf("default Public missing types = %v", got)
	}
	if !def.Missing.Counts("Album", nil) || !def.Missing.Counts("EP", nil) || def.Missing.Counts("Single", nil) || def.Missing.Counts("Album", []string{"Live"}) {
		t.Fatal("default Missing.Counts mismatch")
	}

	// Updating another section keeps unset Missing valid and unchanged.
	other := ConfigUpdate{Sync: &SyncConfig{IntervalHours: 6}}.Apply(def)
	if err := other.Validate(); err != nil {
		t.Fatalf("Validate after unrelated update: %v", err)
	}

	// Explicit empty list is rejected.
	empty := ConfigUpdate{Missing: &MissingConfig{Types: []string{}}}.Apply(def)
	if err := empty.Validate(); err == nil {
		t.Fatal("expected error for empty missing types")
	}

	// Unknown type is rejected.
	bad := ConfigUpdate{Missing: &MissingConfig{Types: []string{"Album", "Upcoming"}}}.Apply(def)
	if err := bad.Validate(); err == nil {
		t.Fatal("expected error for unknown missing type")
	}

	// Deduplicates and respects selected types.
	albumsOnly := ConfigUpdate{Missing: &MissingConfig{Types: []string{"Album", "Album"}}}.Apply(def)
	if err := albumsOnly.Validate(); err != nil {
		t.Fatalf("Validate albumsOnly: %v", err)
	}
	if !slices.Equal(albumsOnly.Missing.Types, []string{"Album"}) {
		t.Fatalf("albumsOnly types = %v", albumsOnly.Missing.Types)
	}
	if !albumsOnly.Missing.Counts("Album", nil) || albumsOnly.Missing.Counts("EP", nil) || albumsOnly.Missing.Counts("Single", nil) {
		t.Fatal("albumsOnly Missing.Counts mismatch")
	}

	withSingles := ConfigUpdate{Missing: &MissingConfig{Types: []string{"Album", "EP", "Single"}}}.Apply(def)
	if !withSingles.Missing.Counts("Single", nil) || withSingles.Missing.Counts("Single", []string{"Remix"}) {
		t.Fatal("withSingles Missing.Counts mismatch")
	}
}
