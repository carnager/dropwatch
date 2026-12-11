// Package dump reads MusicBrainz JSONL dumps without a fixed record-size limit.
package dump

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	"dropwatch/internal/model"
)

// ReadGroups keeps only tracked artist credits in memory. Parsing or tar errors
// reject the entire snapshot so a partial download cannot become a baseline.
func ReadGroups(ctx context.Context, path string, tracked map[string]bool, progress func(int)) (map[string][]model.ReleaseGroup, error) {
	cmd := exec.CommandContext(ctx, "tar", "-I", "xz -T0", "-xOf", path, "--wildcards", "mbdump/*")
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting tar (tar and xz are required): %w", err)
	}
	groups, err := readGroups(ctx, stdout, tracked, progress)
	if err != nil {
		_ = cmd.Process.Kill()
	}
	closeErr := cmd.Wait()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, fmt.Errorf("extracting dump: %w", closeErr)
	}
	return groups, nil
}

type lineBatch struct {
	seq   int
	start int // 1-based record index of the first line in this batch
	lines [][]byte
}

// readBatches splits input into non-empty line batches for parallel parsing.
func readBatches(ctx context.Context, input io.Reader, out chan<- lineBatch) (int, error) {
	reader := bufio.NewReaderSize(input, 4<<20)
	const maxLines = 256
	const maxBytes = 512 << 10
	var lines [][]byte
	batchBytes := 0
	seq := 0
	total := 0
	flush := func() bool {
		if len(lines) == 0 {
			return true
		}
		b := lineBatch{seq: seq, start: total - len(lines) + 1, lines: lines}
		seq++
		lines = nil
		batchBytes = 0
		select {
		case out <- b:
			return true
		case <-ctx.Done():
			return false
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		line, readErr := reader.ReadBytes('\n')
		if readErr != nil && readErr != io.EOF {
			return total, readErr
		}
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			lines = append(lines, trimmed)
			batchBytes += len(trimmed)
			total++
			if len(lines) >= maxLines || batchBytes >= maxBytes {
				if !flush() {
					return total, ctx.Err()
				}
			}
		}
		if readErr == io.EOF {
			break
		}
	}
	if !flush() {
		return total, ctx.Err()
	}
	return total, nil
}

func readGroups(ctx context.Context, input io.Reader, tracked map[string]bool, progress func(int)) (map[string][]model.ReleaseGroup, error) {
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()

	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		workers = 1
	}
	batches := make(chan lineBatch, workers*2)

	type matchedGroup struct {
		seq   int
		idx   int
		group model.ReleaseGroup
	}
	var (
		mu       sync.Mutex
		matched  []matchedGroup
		firstErr error
		parsed   atomic.Int64
		progMu   sync.Mutex
		nextProg int64 = 250000
	)
	setErr := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
			cancel()
		}
		mu.Unlock()
	}

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var local []matchedGroup
			for b := range batches {
				for i, line := range b.lines {
					var record struct {
						ID               string   `json:"id"`
						Title            string   `json:"title"`
						PrimaryType      string   `json:"primary-type"`
						SecondaryTypes   []string `json:"secondary-types"`
						FirstReleaseDate string   `json:"first-release-date"`
						ArtistCredit     []struct {
							Artist struct{ ID string } `json:"artist"`
						} `json:"artist-credit"`
					}
					if err := json.Unmarshal(line, &record); err != nil {
						setErr(fmt.Errorf("record %d: %w", b.start+i, err))
						return
					}
					if record.ID == "" || len(record.ArtistCredit) == 0 {
						setErr(fmt.Errorf("record %d is not a release group", b.start+i))
						return
					}
					seen := map[string]bool{}
					for _, credit := range record.ArtistCredit {
						id := credit.Artist.ID
						if !tracked[id] || seen[id] {
							continue
						}
						seen[id] = true
						pt := record.PrimaryType
						if pt == "" {
							pt = "Other"
						}
						local = append(local, matchedGroup{
							seq: b.seq,
							idx: i,
							group: model.ReleaseGroup{
								ID: record.ID, ArtistID: id, Title: record.Title,
								NormTitle: model.NormalizeTitle(record.Title), PrimaryType: pt,
								SecondaryTypes: record.SecondaryTypes, FirstReleaseDate: record.FirstReleaseDate,
								MBID: record.ID, Sources: []string{"musicbrainz"},
							},
						})
					}
				}
				if progress != nil {
					n := parsed.Add(int64(len(b.lines)))
					progMu.Lock()
					for n >= nextProg {
						progress(int(nextProg))
						nextProg += 250000
					}
					progMu.Unlock()
				}
			}
			if len(local) > 0 {
				mu.Lock()
				matched = append(matched, local...)
				mu.Unlock()
			}
		}()
	}

	total, readErr := readBatches(wctx, input, batches)
	close(batches)
	wg.Wait()

	if firstErr != nil {
		return nil, firstErr
	}
	if readErr != nil {
		return nil, readErr
	}
	if total == 0 {
		return nil, fmt.Errorf("release-group dump is empty")
	}
	slices.SortFunc(matched, func(a, b matchedGroup) int {
		if a.seq != b.seq {
			return a.seq - b.seq
		}
		return a.idx - b.idx
	})
	groups := make(map[string][]model.ReleaseGroup)
	for _, m := range matched {
		groups[m.group.ArtistID] = append(groups[m.group.ArtistID], m.group)
	}
	return groups, nil
}
