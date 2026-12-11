package dump

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"dropwatch/internal/model"
	"dropwatch/internal/mpdclient"
)

// Candidate is one MusicBrainz artist whose name (or credited form) matched a
// library artist. When several share a name, Best picks the one that actually
// has the library's albums.
type Candidate struct {
	Artist model.Artist
	LibKey string // model.NormalizeArtistName of the library name it matched
	Groups []model.ReleaseGroup
}

// Alias is one release title inside a release group, from the release dump.
type Alias struct {
	Norm, Light, ReleaseMBID string
}

// Open streams a dump given as the downloaded .tar.xz or as extracted NDJSON
// (much faster: no xz decompression). Call the returned close func after
// reading; it reports tar failures.
func Open(ctx context.Context, path string) (io.Reader, func() error, error) {
	if strings.HasSuffix(path, ".tar.xz") || strings.HasSuffix(path, ".txz") {
		cmd := exec.CommandContext(ctx, "tar", "-I", "xz -T0", "-xOf", path, "--wildcards", "mbdump/*")
		cmd.Stderr = os.Stderr
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return nil, nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, nil, fmt.Errorf("starting tar (tar and xz are required): %w", err)
		}
		return stdout, cmd.Wait, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	return f, f.Close, nil
}

// FindCandidates scans a release-group dump for artists credited under any of
// the given normalized library names. Malformed records are skipped: a
// user-supplied extract may not be pristine, and a missed record only costs a
// match, never a wrong one.
func FindCandidates(ctx context.Context, path string, names map[string]bool, progress func(records int)) ([]*Candidate, error) {
	cands, _, err := FindCandidatesWithMBIDs(ctx, path, names, nil, progress)
	return cands, err
}

// FindCandidatesWithMBIDs is like FindCandidates and additionally resolves
// release-group MBIDs (rgMBIDs maps release-group MBID -> normalized library
// artist key) directly to their first credited artist, avoiding online
// CreditedArtist lookups when library files carry release-group ID tags.
func FindCandidatesWithMBIDs(ctx context.Context, path string, names map[string]bool, rgMBIDs map[string]string, progress func(records int)) ([]*Candidate, map[string]model.Artist, error) {
	input, closeDump, err := Open(ctx, path)
	if err != nil {
		return nil, nil, err
	}
	cands, byMBID, err := findCandidates(ctx, input, names, rgMBIDs, progress)
	closeErr := closeDump()
	if err != nil {
		return nil, nil, err
	}
	if closeErr != nil {
		return nil, nil, fmt.Errorf("reading dump: %w", closeErr)
	}
	return cands, byMBID, nil
}

func findCandidates(ctx context.Context, input io.Reader, names map[string]bool, rgMBIDs map[string]string, progress func(int)) ([]*Candidate, map[string]model.Artist, error) {
	type rgLine struct {
		ID               string   `json:"id"`
		Title            string   `json:"title"`
		PrimaryType      string   `json:"primary-type"`
		SecondaryTypes   []string `json:"secondary-types"`
		FirstReleaseDate string   `json:"first-release-date"`
		ArtistCredit     []struct {
			Name       string `json:"name"`
			JoinPhrase string `json:"joinphrase"`
			Artist     struct {
				ID       string `json:"id"`
				Name     string `json:"name"`
				SortName string `json:"sort-name"`
			} `json:"artist"`
		} `json:"artist-credit"`
	}
	type candHit struct {
		seq        int
		idx        int
		artist     model.Artist
		libKey     string
		group      model.ReleaseGroup
		mbidLibKey string
	}

	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		workers = 1
	}
	batches := make(chan lineBatch, workers*2)

	var (
		mu       sync.Mutex
		hits     []candHit
		valid    atomic.Int64
		progMu   sync.Mutex
		nextProg int64 = 250000
	)

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var local []candHit
			makeGroup := func(artistID string, rg rgLine) model.ReleaseGroup {
				pt := rg.PrimaryType
				if pt == "" {
					pt = "Other"
				}
				return model.ReleaseGroup{
					ID: rg.ID, ArtistID: artistID, Title: rg.Title,
					NormTitle: model.NormalizeTitle(rg.Title), PrimaryType: pt,
					SecondaryTypes: rg.SecondaryTypes, FirstReleaseDate: rg.FirstReleaseDate,
					MBID: rg.ID, Sources: []string{"musicbrainz"},
				}
			}
			for b := range batches {
				batchValid := int64(0)
				for i, line := range b.lines {
					var rg rgLine
					if json.Unmarshal(line, &rg) != nil || len(rg.ArtistCredit) == 0 {
						continue
					}
					batchValid++
					for _, credit := range rg.ArtistCredit {
						if credit.Artist.ID == model.VariousArtistsMBID || credit.Artist.ID == model.UnknownArtistMBID {
							continue
						}
						if key := model.NormalizeArtistName(credit.Artist.Name); names[key] {
							local = append(local, candHit{
								seq: b.seq, idx: i,
								artist: model.Artist{ID: credit.Artist.ID, Name: credit.Artist.Name, SortName: credit.Artist.SortName},
								libKey: key, group: makeGroup(credit.Artist.ID, rg),
							})
						} else if key := model.NormalizeArtistName(credit.Name); credit.Name != "" && names[key] {
							local = append(local, candHit{
								seq: b.seq, idx: i,
								artist: model.Artist{ID: credit.Artist.ID, Name: credit.Artist.Name, SortName: credit.Artist.SortName},
								libKey: key, group: makeGroup(credit.Artist.ID, rg),
							})
						}
					}
					if len(rg.ArtistCredit) > 1 {
						var full strings.Builder
						for _, credit := range rg.ArtistCredit {
							full.WriteString(credit.Name)
							full.WriteString(credit.JoinPhrase)
						}
						first := rg.ArtistCredit[0].Artist
						if key := model.NormalizeArtistName(full.String()); names[key] && first.ID != model.VariousArtistsMBID && first.ID != model.UnknownArtistMBID {
							local = append(local, candHit{
								seq: b.seq, idx: i,
								artist: model.Artist{ID: first.ID, Name: full.String(), SortName: full.String()},
								libKey: key, group: makeGroup(first.ID, rg),
							})
						}
					}
					if len(rgMBIDs) > 0 {
						if libKey, ok := rgMBIDs[rg.ID]; ok {
							first := rg.ArtistCredit[0].Artist
							if first.ID != "" && first.ID != model.VariousArtistsMBID && first.ID != model.UnknownArtistMBID {
								local = append(local, candHit{
									seq: b.seq, idx: i,
									artist:     model.Artist{ID: first.ID, Name: first.Name, SortName: first.SortName},
									mbidLibKey: libKey,
								})
							}
						}
					}
				}
				if batchValid > 0 {
					n := valid.Add(batchValid)
					if progress != nil {
						progMu.Lock()
						for n >= nextProg {
							progress(int(nextProg))
							nextProg += 250000
						}
						progMu.Unlock()
					}
				}
			}
			if len(local) > 0 {
				mu.Lock()
				hits = append(hits, local...)
				mu.Unlock()
			}
		}()
	}

	_, readErr := readBatches(ctx, input, batches)
	close(batches)
	wg.Wait()

	if readErr != nil {
		return nil, nil, readErr
	}
	if valid.Load() == 0 {
		return nil, nil, fmt.Errorf("release-group dump is empty")
	}

	slices.SortFunc(hits, func(a, b candHit) int {
		if a.seq != b.seq {
			return a.seq - b.seq
		}
		return a.idx - b.idx
	})

	byID := map[string]*Candidate{}
	var order []*Candidate
	byMBID := map[string]model.Artist{}
	for _, h := range hits {
		if h.mbidLibKey != "" {
			if _, exists := byMBID[h.mbidLibKey]; !exists {
				byMBID[h.mbidLibKey] = h.artist
			}
			continue
		}
		c, ok := byID[h.artist.ID+"\x00"+h.libKey]
		if !ok {
			c = &Candidate{Artist: h.artist, LibKey: h.libKey}
			byID[h.artist.ID+"\x00"+h.libKey] = c
			order = append(order, c)
		}
		c.Groups = append(c.Groups, h.group)
	}
	return order, byMBID, nil
}

// MatchGroups finds the candidate's release groups matching one library
// album: by MBID (release group, or release via aliases), by normalized group
// title, or by any release-title alias.
func MatchGroups(c *Candidate, alb mpdclient.Album, aliases map[string][]Alias) []*model.ReleaseGroup {
	norm := model.NormalizeTitle(alb.Title)
	light := model.NormalizeTitleLight(alb.Title)
	var out []*model.ReleaseGroup
	for i := range c.Groups {
		g := &c.Groups[i]
		ok := (alb.MBID != "" && g.MBID == alb.MBID) || g.NormTitle == norm
		if !ok {
			for _, a := range aliases[g.ID] {
				if a.Norm == norm || a.Light == light || (alb.MBID != "" && a.ReleaseMBID == alb.MBID) {
					ok = true
					break
				}
			}
		}
		if ok {
			out = append(out, g)
		}
	}
	return out
}

// Best picks, per library name, the candidate with the most library albums in
// its discography, then the largest discography. Only confident matches are
// returned: the name matched AND at least one library album was found.
// albums is keyed like Candidate.LibKey.
func Best(cands []*Candidate, albums map[string][]mpdclient.Album, aliases map[string][]Alias) map[string]*Candidate {
	type scored struct {
		c     *Candidate
		score int
	}
	best := map[string]scored{}
	for _, c := range cands {
		lib, ok := albums[c.LibKey]
		if !ok {
			continue
		}
		n := 0
		for _, alb := range lib {
			if len(MatchGroups(c, alb, aliases)) > 0 {
				n++
			}
		}
		cur, ok := best[c.LibKey]
		if !ok || n > cur.score || (n == cur.score && len(c.Groups) > len(cur.c.Groups)) {
			best[c.LibKey] = scored{c, n}
		}
	}
	out := make(map[string]*Candidate, len(best))
	for key, s := range best {
		if s.score > 0 {
			out[key] = s.c
		}
	}
	return out
}
