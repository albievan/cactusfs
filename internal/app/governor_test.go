package app_test

import (
	"bytes"
	"sync"
	"testing"
	"testing/quick"

	"github.com/albievan/cactusfs/internal/app"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

func TestTheGovernorsBudget(t *testing.T) {
	t.Parallel()
	alice := iam.Principal{User: "alice"}
	tests := []struct {
		name               string
		max                int
		uploads, downloads int
		budget             int
		shares             map[int]int
	}{
		{"idle", 32, 0, 0, 32, map[int]int{0: 32, 1: 32, 2: 16, 3: 10, 40: 1}},
		{"one upload takes four", 32, 1, 0, 28, map[int]int{1: 28, 2: 14}},
		{"one download takes two", 32, 0, 1, 30, map[int]int{1: 30, 4: 7}},
		{"uploads before downloads", 32, 3, 5, 10, map[int]int{1: 10, 3: 3}},
		{"never below one", 8, 10, 10, 1, map[int]int{1: 1, 5: 1}},
		{"bounded below", 1, 0, 0, app.MinBackgroundWorkers, nil},
		{"bounded above", 100000, 0, 0, app.MaxBackgroundWorkers, nil},
		{"zero is the default", 0, 0, 0, app.DefaultBackgroundWorkers(), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g := app.NewGovernor(tt.max)
			for range tt.uploads {
				g.Foreground(alice, app.LoadUpload)
			}
			for range tt.downloads {
				g.Foreground(alice, app.LoadDownload)
			}
			if g.Budget() != tt.budget {
				t.Errorf("Budget = %d, want %d", g.Budget(), tt.budget)
			}
			for running, want := range tt.shares {
				if got := g.Share(running); got != want {
					t.Errorf("Share(%d) = %d, want %d", running, got, want)
				}
			}
			if load := g.Load("n1"); load.Uploads != tt.uploads || load.Downloads != tt.downloads || load.Budget != tt.budget || load.Node != "n1" {
				t.Errorf("Load = %+v", load)
			}
		})
	}
	if d := app.DefaultBackgroundWorkers(); d < app.MinBackgroundWorkers || d > app.MaxBackgroundWorkers {
		t.Errorf("DefaultBackgroundWorkers = %d", d)
	}
}

// TestGovernorShares: whatever the load and the number of activities, each
// has at least one worker, and together they exceed the budget only by
// those floors.
func TestGovernorShares(t *testing.T) {
	t.Parallel()
	property := func(maxWorkers, uploads, downloads, running uint8) bool {
		g := app.NewGovernor(int(maxWorkers))
		for range int(uploads % 64) {
			g.Foreground(iam.Principal{User: "u"}, app.LoadUpload)
		}
		for range int(downloads % 64) {
			g.Foreground(iam.Principal{User: "u"}, app.LoadDownload)
		}
		n := int(running%32) + 1
		share := g.Share(n)
		return share >= 1 && share*n <= max(g.Budget(), n) && g.Budget() <= g.Max()
	}
	if err := quick.Check(property, nil); err != nil {
		t.Error(err)
	}
}

func TestForegroundIsCountedOnce(t *testing.T) {
	t.Parallel()
	g := app.NewGovernor(16)
	changed := g.Changed()
	release := g.Foreground(iam.Principal{User: "alice"}, app.LoadUpload)
	select {
	case <-changed:
	default:
		t.Error("an upload did not wake the runners")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(release)
	}
	wg.Wait()
	if up, down := g.InFlight(); up != 0 || down != 0 || g.Budget() != 16 {
		t.Errorf("after releasing eight times: %d uploads, %d downloads, budget %d", up, down, g.Budget())
	}
	// A service of the node is background work itself.
	g.Foreground(iam.Principal{Service: iam.ServiceLifecycle}, app.LoadUpload)()
	g.Foreground(iam.Principal{Service: iam.ServiceReplication}, app.LoadDownload)
	if up, down := g.InFlight(); up != 0 || down != 0 {
		t.Errorf("a service was counted: %d, %d", up, down)
	}
	if threads, conns := g.Running(); threads != 0 || conns != 0 {
		t.Errorf("Running = %d, %d", threads, conns)
	}
	// Without a governor nothing is counted, and nothing fails.
	var none *app.Governor
	none.Foreground(iam.Principal{User: "alice"}, app.LoadDownload)()
}

// probeReader tells, while it is read, how many uploads the governor counts.
type probeReader struct {
	data *bytes.Reader
	read bool
	seen func()
}

func (p *probeReader) Read(b []byte) (int, error) {
	if !p.read {
		p.read = true
		p.seen()
	}
	return p.data.Read(b)
}

// TestObjectsAreCountedAsForeground: a put counts as an upload while its
// body is read, a get as a download until its body is closed, and a get
// that fails, or a preview, counts nothing when it returns.
func TestObjectsAreCountedAsForeground(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	g := app.NewGovernor(32)
	objects := f.objectServiceWith(t, func(cfg *app.ObjectServiceConfig) { cfg.Governor = g })
	f.createBucket(t, "b")
	var during int
	body := &probeReader{data: bytes.NewReader([]byte("hello")), seen: func() { during, _ = g.InFlight() }}
	if _, err := objects.Put(t.Context(), porttest.Root(), app.PutInput{Bucket: "b", Key: "k", Body: body, Size: 5}); err != nil {
		t.Fatal(err)
	}
	if up, _ := g.InFlight(); during != 1 || up != 0 {
		t.Errorf("uploads during the put %d, after %d", during, up)
	}
	out, err := objects.Get(t.Context(), porttest.Root(), app.GetInput{Bucket: "b", Key: "k"})
	if err != nil {
		t.Fatal(err)
	}
	if _, down := g.InFlight(); down != 1 || g.Budget() != 30 {
		t.Errorf("downloads while the body is open %d, budget %d", down, g.Budget())
	}
	if err := out.Body.Close(); err != nil {
		t.Fatal(err)
	}
	_ = out.Body.Close()
	if _, down := g.InFlight(); down != 0 {
		t.Errorf("downloads after the body was closed twice: %d", down)
	}
	if _, err := objects.Get(t.Context(), porttest.Root(), app.GetInput{Bucket: "b", Key: "missing"}); err == nil {
		t.Fatal("a get of nothing succeeded")
	}
	if _, down := g.InFlight(); down != 0 {
		t.Errorf("a failed get is still counted: %d", down)
	}
	preview, err := objects.Preview(t.Context(), porttest.Root(), app.PreviewInput{Bucket: "b", Key: "k"})
	if err == nil {
		if _, down := g.InFlight(); down != 1 {
			t.Errorf("downloads while a preview is open: %d", down)
		}
		_ = preview.Body.Close()
	}
	if _, down := g.InFlight(); down != 0 {
		t.Errorf("a preview is still counted: %d", down)
	}
}
