package sources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"dropwatch/internal/model"
)

// MusicBrainz is the primary source. It is rate-limited to ~1 request/second
// per their API policy and requires a meaningful User-Agent.
type MusicBrainz struct {
	client    *http.Client
	userAgent string
	throttle  <-chan time.Time
}

func NewMusicBrainz(userAgent string) *MusicBrainz {
	return &MusicBrainz{
		client:    &http.Client{Timeout: 15 * time.Second},
		userAgent: userAgent,
		throttle:  time.Tick(1100 * time.Millisecond),
	}
}

func (m *MusicBrainz) get(ctx context.Context, path string, params url.Values, out any) error {
	params.Set("fmt", "json")
	u := "https://musicbrainz.org/ws/2/" + path + "?" + params.Encode()
	// MusicBrainz returns 503 when it sheds load, even for clients that stay
	// under 1 req/s. Back off and retry so bulk syncs don't fall over, while
	// keeping total wait bounded so one request cannot stall a sync for minutes.
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		select {
		case <-m.throttle:
		case <-ctx.Done():
			return ctx.Err()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return err
		}
		req.Header.Set("User-Agent", m.userAgent)
		resp, err := m.client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusTooManyRequests {
			resp.Body.Close()
			lastErr = fmt.Errorf("musicbrainz: %s returned %s", path, resp.Status)
			select {
			case <-time.After(time.Duration(attempt+1) * 2 * time.Second):
			case <-ctx.Done():
				return ctx.Err()
			}
			continue
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return fmt.Errorf("musicbrainz: %s: %w", path, ErrNotFound)
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("musicbrainz: %s returned %s", path, resp.Status)
		}
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return lastErr
}

// ErrNotFound reports an MBID MusicBrainz doesn't know (of that entity type).
var ErrNotFound = errors.New("not found")

// CreditedArtist returns the first credited artist of a release, or of a
// release group when mbid is one of those instead (MPD exposes release-group
// IDs, Subsonic and melody release IDs). Credits keep the name an album came
// out under, so "Kari" on "Pilot" resolves to Kari Rueslåtten. Various
// Artists and [unknown] count as no artist.
func (m *MusicBrainz) CreditedArtist(ctx context.Context, mbid string) (model.Artist, bool, error) {
	var res struct {
		ArtistCredit []struct {
			Artist struct {
				ID             string `json:"id"`
				Name           string `json:"name"`
				SortName       string `json:"sort-name"`
				Disambiguation string `json:"disambiguation"`
			} `json:"artist"`
		} `json:"artist-credit"`
	}
	params := url.Values{"inc": {"artist-credits"}}
	err := m.get(ctx, "release/"+mbid, params, &res)
	if errors.Is(err, ErrNotFound) {
		err = m.get(ctx, "release-group/"+mbid, url.Values{"inc": {"artist-credits"}}, &res)
	}
	if errors.Is(err, ErrNotFound) {
		return model.Artist{}, false, nil
	}
	if err != nil || len(res.ArtistCredit) == 0 {
		return model.Artist{}, false, err
	}
	a := res.ArtistCredit[0].Artist
	if a.ID == model.VariousArtistsMBID || a.ID == model.UnknownArtistMBID {
		return model.Artist{}, false, nil
	}
	return model.Artist{ID: a.ID, Name: a.Name, SortName: a.SortName, Disambiguation: a.Disambiguation}, true, nil
}

// SearchArtists finds artists by name. It first searches for the exact
// quoted phrase — which also matches aliases, e.g. "Agua de Annique" resolves
// to Anneke van Giersbergen — and only falls back to fuzzy matching when the
// phrase finds nothing, keeping lookalike noise out of good queries.
func (m *MusicBrainz) SearchArtists(ctx context.Context, query string) ([]model.Artist, error) {
	phrase := `"` + strings.ReplaceAll(query, `"`, `\"`) + `"`
	artists, err := m.searchArtists(ctx, phrase)
	if err != nil || len(artists) > 0 {
		return artists, err
	}
	return m.searchArtists(ctx, query)
}

func (m *MusicBrainz) searchArtists(ctx context.Context, query string) ([]model.Artist, error) {
	var res struct {
		Artists []struct {
			ID             string `json:"id"`
			Name           string `json:"name"`
			SortName       string `json:"sort-name"`
			Disambiguation string `json:"disambiguation"`
			Country        string `json:"country"`
			Score          int    `json:"score"`
			Aliases        []struct {
				Name     string `json:"name"`
				SortName string `json:"sort-name"`
			} `json:"aliases"`
		} `json:"artists"`
	}
	params := url.Values{"query": {query}, "limit": {"10"}}
	if err := m.get(ctx, "artist", params, &res); err != nil {
		return nil, err
	}
	artists := make([]model.Artist, 0, len(res.Artists))
	for _, a := range res.Artists {
		artist := model.Artist{
			ID:             a.ID,
			Name:           a.Name,
			SortName:       a.SortName,
			Disambiguation: a.Disambiguation,
			Country:        a.Country,
		}
		for _, al := range a.Aliases {
			artist.Aliases = append(artist.Aliases, al.Name, al.SortName)
		}
		artists = append(artists, artist)
	}
	return artists, nil
}

// ReleaseGroups fetches all release groups for an artist MBID, paging as
// needed. It also returns the distinct credited-name forms seen on those
// groups — "Star Anna and the Laughing Dogs" for the artist "Star Anna" —
// which callers store as artist name aliases.
func (m *MusicBrainz) ReleaseGroups(ctx context.Context, artistMBID string) ([]model.ReleaseGroup, []string, error) {
	const pageSize = 100
	const maxPages = 15 // cap prolific/classical catalogs; full history comes from dumps
	var groups []model.ReleaseGroup
	creditSet := map[string]bool{}
	for page, offset := 0, 0; page < maxPages; page, offset = page+1, offset+pageSize {
		var res struct {
			Count         int `json:"release-group-count"`
			ReleaseGroups []struct {
				ID               string   `json:"id"`
				Title            string   `json:"title"`
				PrimaryType      string   `json:"primary-type"`
				SecondaryTypes   []string `json:"secondary-types"`
				FirstReleaseDate string   `json:"first-release-date"`
				ArtistCredit     []struct {
					Name       string `json:"name"`
					JoinPhrase string `json:"joinphrase"`
					Artist     struct {
						ID string `json:"id"`
					} `json:"artist"`
				} `json:"artist-credit"`
			} `json:"release-groups"`
		}
		params := url.Values{
			"artist": {artistMBID},
			"inc":    {"artist-credits"},
			"limit":  {fmt.Sprint(pageSize)},
			"offset": {fmt.Sprint(offset)},
		}
		if err := m.get(ctx, "release-group", params, &res); err != nil {
			return nil, nil, err
		}
		for _, rg := range res.ReleaseGroups {
			var full strings.Builder
			for _, c := range rg.ArtistCredit {
				full.WriteString(c.Name)
				full.WriteString(c.JoinPhrase)
				if c.Artist.ID == artistMBID && c.Name != "" {
					creditSet[c.Name] = true
				}
			}
			// A joint credit names the release after its first artist; as an
			// alias of a guest it would pull the lead's albums to the guest.
			if s := full.String(); s != "" && rg.ArtistCredit[0].Artist.ID == artistMBID {
				creditSet[s] = true
			}
			pt := rg.PrimaryType
			if pt == "" {
				pt = "Other"
			}
			groups = append(groups, model.ReleaseGroup{
				ID:               rg.ID,
				ArtistID:         artistMBID,
				Title:            rg.Title,
				NormTitle:        model.NormalizeTitle(rg.Title),
				PrimaryType:      pt,
				SecondaryTypes:   rg.SecondaryTypes,
				FirstReleaseDate: rg.FirstReleaseDate,
				MBID:             rg.ID,
				Sources:          []string{"musicbrainz"},
			})
		}
		if offset+pageSize >= res.Count || len(res.ReleaseGroups) == 0 {
			break
		}
	}
	credits := make([]string, 0, len(creditSet))
	for name := range creditSet {
		credits = append(credits, name)
	}
	return groups, credits, nil
}

// ReleaseAlias links one release title (and its release MBID) to its release
// group. Release titles often differ from the group title — reissues like
// "Aaliyah: Edition 2004" — so matching a library against them is far more
// reliable than title normalization alone.
type ReleaseAlias struct {
	ReleaseMBID    string
	Title          string
	ReleaseGroupID string
}

// ReleaseAliases fetches releases for an artist with their release-group IDs,
// capped so prolific artists (which can have thousands of editions on
// MusicBrainz) never stall a sync for minutes. Use the release dump for full
// edition coverage.
func (m *MusicBrainz) ReleaseAliases(ctx context.Context, artistMBID string) ([]ReleaseAlias, error) {
	const pageSize = 100
	const maxPages = 5
	var out []ReleaseAlias
	for page, offset := 0, 0; page < maxPages; page, offset = page+1, offset+pageSize {
		var res struct {
			Count    int `json:"release-count"`
			Releases []struct {
				ID           string `json:"id"`
				Title        string `json:"title"`
				ReleaseGroup struct {
					ID string `json:"id"`
				} `json:"release-group"`
			} `json:"releases"`
		}
		params := url.Values{
			"artist": {artistMBID},
			"inc":    {"release-groups"},
			"limit":  {fmt.Sprint(pageSize)},
			"offset": {fmt.Sprint(offset)},
		}
		if err := m.get(ctx, "release", params, &res); err != nil {
			return nil, err
		}
		for _, r := range res.Releases {
			if r.ReleaseGroup.ID == "" {
				continue
			}
			out = append(out, ReleaseAlias{ReleaseMBID: r.ID, Title: r.Title, ReleaseGroupID: r.ReleaseGroup.ID})
		}
		if offset+pageSize >= res.Count || len(res.Releases) == 0 {
			break
		}
	}
	return out, nil
}

// LookupArtist fetches an artist directly by MBID (canonical, unlike search,
// which depends on the search indexer). It also returns the artist's
// registered name aliases and the linked Discogs artist ID from the URL
// relations (0 when none is linked).
func (m *MusicBrainz) LookupArtist(ctx context.Context, artistMBID string) (model.Artist, []string, int64, error) {
	var res struct {
		ID             string `json:"id"`
		Name           string `json:"name"`
		SortName       string `json:"sort-name"`
		Disambiguation string `json:"disambiguation"`
		Country        string `json:"country"`
		Aliases        []struct {
			Name string `json:"name"`
		} `json:"aliases"`
		Relations []struct {
			Type string `json:"type"`
			URL  struct {
				Resource string `json:"resource"`
			} `json:"url"`
		} `json:"relations"`
	}
	params := url.Values{"inc": {"url-rels aliases"}}
	if err := m.get(ctx, "artist/"+artistMBID, params, &res); err != nil {
		return model.Artist{}, nil, 0, err
	}
	artist := model.Artist{
		ID:             res.ID,
		Name:           res.Name,
		SortName:       res.SortName,
		Disambiguation: res.Disambiguation,
		Country:        res.Country,
	}
	var aliases []string
	for _, a := range res.Aliases {
		if a.Name != "" {
			aliases = append(aliases, a.Name)
		}
	}
	var discogsID int64
	for _, rel := range res.Relations {
		if rel.Type != "discogs" {
			continue
		}
		// e.g. https://www.discogs.com/artist/125246
		parts := strings.Split(strings.TrimRight(rel.URL.Resource, "/"), "/")
		var id int64
		if _, err := fmt.Sscanf(parts[len(parts)-1], "%d", &id); err == nil && id > 0 {
			discogsID = id
			break
		}
	}
	return artist, aliases, discogsID, nil
}
