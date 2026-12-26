package app

import (
	"encoding/binary"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
)

// chainOf is a chain of n configuration manifests of one repository, each
// naming the one before it, oldest first. Their hashes are made up:
// checkChains reads them, it does not compute them.
func chainOf(n uint64) []repo.Link {
	at := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	links := make([]repo.Link, 0, n)
	for seq := uint64(1); seq <= n; seq++ {
		var hash repo.ID
		binary.BigEndian.PutUint64(hash[:], seq)
		m := repo.Manifest{
			RepoID: strings.Repeat("ab", backup.RepoIDBytes), Purpose: backup.PurposeConfig, RunID: fmt.Sprintf("%032x", seq),
			Sequence: seq, Cut: seq, Plan: "nightly",
			CutTime: at.Add(time.Duration(len(links)) * time.Minute), CreatedAt: at.Add(time.Duration(len(links)) * time.Minute),
		}
		if len(links) > 0 {
			m.Previous = links[len(links)-1].Hash
		}
		links = append(links, repo.Link{Manifest: m, Hash: hash})
	}
	return links
}

// TestCheckChains: the chain that leads to each manifest is checked in one
// pass, each manifest against the one it names (review of PLAN BQ.28b): a
// long chain verifies, link by link, as repo.VerifyChain would verify it
// whole; a manifest that breaks it breaks what follows it; one pruned
// leaves a gap; one named that comes after is out of sequence - and so is
// what follows it, where chainTo, stopping at the loop, would check less (a
// loop of hashes cannot be made: each covers the one it names).
func TestCheckChains(t *testing.T) {
	t.Parallel()
	const long = 20000
	for _, tc := range []struct {
		name    string
		links   func() []repo.Link
		lengths map[int]int
		broken  map[int]bool
		loop    bool
	}{
		{"a long chain", func() []repo.Link { return chainOf(long) }, map[int]int{0: 1, 1: 2, long - 1: long}, nil, false},
		{"a cut that goes back breaks what follows", func() []repo.Link {
			links := chainOf(10)
			links[4].Manifest.Cut = 1
			return links
		}, nil, map[int]bool{3: false, 4: true, 5: true, 9: true}, false},
		{"a pruned manifest leaves a gap", func() []repo.Link {
			links := chainOf(10)
			return append(links[:4], links[5:]...)
		}, map[int]int{3: 4, 4: 1, 8: 5}, map[int]bool{4: false, 8: false}, false},
		{"a manifest that names a later one", func() []repo.Link {
			links := chainOf(3)
			links[1].Manifest.Previous = links[2].Hash
			return links
		}, nil, map[int]bool{0: false, 1: true, 2: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			links := tc.links()
			got := checkChains(links)
			if len(got) != len(links) {
				t.Fatalf("checkChains checked %d of %d", len(got), len(links))
			}
			for i, want := range tc.lengths {
				if c := got[links[i].Hash]; c.length != want {
					t.Errorf("the chain to %d has %d links, want %d", i, c.length, want)
				}
			}
			for i, want := range tc.broken {
				if c := got[links[i].Hash]; (c.err != nil) != want {
					t.Errorf("the chain to %d: %v, want broken %v", i, c.err, want)
				}
			}
			if tc.broken == nil {
				for i, l := range links {
					if c := got[l.Hash]; c.err != nil {
						t.Fatalf("the chain to %d: %v", i, c.err)
					}
				}
			}
			if tc.loop {
				return
			}
			// As repo.VerifyChain finds the whole chain, for a few.
			for _, i := range []int{0, len(links) / 2, len(links) - 1} {
				_, whole := repo.VerifyChain(chainTo(links[i], byHashOf(links)), links[i].Hash)
				if (whole != nil) != (got[links[i].Hash].err != nil) {
					t.Errorf("the chain to %d: %v in one pass, %v whole", i, got[links[i].Hash].err, whole)
				}
			}
		})
	}
}

// byHashOf indexes links by their hashes.
func byHashOf(links []repo.Link) map[repo.ID]repo.Link {
	out := make(map[repo.ID]repo.Link, len(links))
	for _, l := range links {
		out[l.Hash] = l
	}
	return out
}
