package backups3_test

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/albievan/cactusfs/internal/adapters/backups3"
	"github.com/albievan/cactusfs/internal/adapters/sealed"
	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/backup/repo"
	"github.com/albievan/cactusfs/internal/ports"
	"github.com/albievan/cactusfs/internal/ports/porttest"
)

func chunk(t *testing.T, seed string) string {
	t.Helper()
	name, err := repo.ObjectName(repo.ClassChunk, repo.ID(sha256.Sum256([]byte(seed))))
	if err != nil {
		t.Fatal(err)
	}
	return name
}

// TestContractWithoutLock: over a bucket without Object Lock the
// repository behaves as every ports.BackupRepository must.
func TestContractWithoutLock(t *testing.T) {
	t.Parallel()
	porttest.BackupRepositoryContract(t, false, func(t *testing.T) (ports.BackupRepository, *porttest.Clock) {
		t.Helper()
		return newSite(t, false).repository(backup.LockNone), nil
	})
}

// TestContractWithLock: over a bucket with Object Lock, and a destination
// in governance mode, retentions are kept by the endpoint, extended only,
// and met by a deletion until they pass.
func TestContractWithLock(t *testing.T) {
	t.Parallel()
	porttest.BackupRepositoryContract(t, true, func(t *testing.T) (ports.BackupRepository, *porttest.Clock) {
		t.Helper()
		s := newSite(t, true)
		return s.repository(backup.LockGovernance), s.clock
	})
}

// TestWritesCarryTheirRetention: an object is written below the prefix and
// the repository's root, with the destination's retention of its days -
// sent whole, or as signed chunks with the retention put after it.
func TestWritesCarryTheirRetention(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		buffer int64
	}{{"whole", 1 << 20}, {"chunks", 4}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newSite(t, true)
			r := s.repository(backup.LockCompliance)
			backups3.SetBufferBytes(r, tc.buffer)
			name := chunk(t, tc.name)
			content := bytes.Repeat([]byte("sealed!"), 100)
			if created, err := r.Put(t.Context(), name, bytes.NewReader(content), int64(len(content))); err != nil || !created {
				t.Fatalf("Put = %v, %v", created, err)
			}
			info, err := r.Stat(t.Context(), name)
			if err != nil {
				t.Fatal(err)
			}
			if want := siteNow.Add(7 * 24 * time.Hour); !info.RetainUntil.Equal(want) || info.Size != int64(len(content)) {
				t.Errorf("Stat = %+v, want a retention until %v", info, want)
			}
			status, body := s.root(http.MethodGet, "/"+bucketName+"/"+prefix+"/"+repo.Root+"/"+name, nil, nil)
			if status != http.StatusOK || !bytes.Equal(body, content) {
				t.Errorf("the object at its key = %d, %d bytes", status, len(body))
			}
			if err := r.Delete(t.Context(), name); !errors.Is(err, domain.ErrObjectLocked) {
				t.Errorf("Delete under compliance = %v, want %v", err, domain.ErrObjectLocked)
			}
			body2, size, err := r.Get(t.Context(), name)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := io.ReadAll(body2)
			_ = body2.Close()
			if size != int64(len(content)) || !bytes.Equal(got, content) {
				t.Errorf("Get = %d bytes of %d", len(got), size)
			}
			if _, err := r.Put(t.Context(), chunk(t, "short"), strings.NewReader("abc"), 9); !errors.Is(err, domain.ErrInvalidArgument) && tc.buffer > 9 {
				t.Errorf("a short whole body = %v", err)
			}
		})
	}
}

// TestProbe asks the bucket whether it has Object Lock.
func TestProbe(t *testing.T) {
	t.Parallel()
	locked := newSite(t, true)
	if caps, err := locked.repository(backup.LockGovernance).Probe(t.Context()); err != nil || !caps.ObjectLock {
		t.Errorf("Probe of a locked bucket = %+v, %v", caps, err)
	}
	plain := newSite(t, false)
	if caps, err := plain.repository(backup.LockNone).Probe(t.Context()); err != nil || caps.ObjectLock {
		t.Errorf("Probe of a plain bucket = %+v, %v", caps, err)
	}
	if _, err := plain.repository(backup.LockGovernance).Probe(t.Context()); !errors.Is(err, domain.ErrLockNotConfigured) {
		t.Errorf("Probe of a lock mode over a plain bucket = %v, want %v", err, domain.ErrLockNotConfigured)
	}
}

// TestListingLeavesOutForeignObjects: what someone else put below the
// root is passed by, page after page.
func TestListingLeavesOutForeignObjects(t *testing.T) {
	t.Parallel()
	s := newSite(t, false)
	r := s.repository(backup.LockNone)
	for _, foreign := range []string{"chunks/00/notes.txt", "chunks/00/a", "chunks/00/b", "chunks/00/c"} {
		if status, body := s.root(http.MethodPut, "/"+bucketName+"/"+prefix+"/"+repo.Root+"/"+foreign, nil, []byte("x")); status != http.StatusOK {
			t.Fatalf("put %s = %d %s", foreign, status, body)
		}
	}
	name := chunk(t, "mine")
	if _, err := r.Put(t.Context(), name, strings.NewReader("x"), 1); err != nil {
		t.Fatal(err)
	}
	got, more, err := r.List(t.Context(), "chunks/", "", 1)
	if err != nil || more || len(got) != 1 || got[0].Name != name {
		t.Fatalf("List = %v, %v, %v", got, more, err)
	}
	if _, _, err := r.List(t.Context(), "", "", 0); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("List with no limit = %v", err)
	}
}

// TestRefusals: the endpoint's refusals and failures wrap the sentinels the
// port names.
func TestRefusals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
		code   string
		want   error
	}{
		{"denied", http.StatusForbidden, "AccessDenied", domain.ErrAccessDenied},
		{"busy", http.StatusServiceUnavailable, "SlowDown", domain.ErrUnavailable},
		{"no bucket", http.StatusNotFound, "NoSuchBucket", domain.ErrUnavailable},
		{"conflict", http.StatusConflict, "ConditionalRequestConflict", domain.ErrConflict},
		{"bad", http.StatusBadRequest, "InvalidRequest", domain.ErrInvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newSite(t, false)
			r := s.repository(backup.LockNone)
			s.mu.Lock()
			s.script = func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(tc.status)
				if req.Method != http.MethodHead {
					_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code></Error>", tc.code)
				}
			}
			s.mu.Unlock()
			name := chunk(t, "x")
			if _, _, err := r.Get(t.Context(), name); !errors.Is(err, tc.want) {
				t.Errorf("Get = %v, want %v", err, tc.want)
			}
			if _, _, err := r.List(t.Context(), "", "", 5); !errors.Is(err, tc.want) {
				t.Errorf("List = %v, want %v", err, tc.want)
			}
			if _, err := r.Probe(t.Context()); !errors.Is(err, tc.want) {
				t.Errorf("Probe = %v, want %v", err, tc.want)
			}
		})
	}
}

// TestSecretNeverShown: the secret is in no request, no error, no printed
// form and no log line; nor are the bucket, the prefix or a name in an
// error.
func TestSecretNeverShown(t *testing.T) {
	t.Parallel()
	s := newSite(t, true)
	r := s.repository(backup.LockGovernance)
	name := chunk(t, "leak")
	if _, err := r.Put(t.Context(), name, strings.NewReader("data"), 4); err != nil {
		t.Fatal(err)
	}
	if err := r.Retain(t.Context(), name, siteNow.Add(30*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	_, _, _ = r.List(t.Context(), "", "", 10)
	_ = r.Delete(t.Context(), name)

	// A wrong secret: refused, and the error says so and no more.
	kms := newKMS(t)
	wrong := []byte("wrong-secret-0123456789abcdef")
	bad, err := backups3.Open(backups3.Config{
		Destination: s.destination(kms, wrong, backup.LockNone), Secrets: sealed.KMS{KMS: kms}, Client: s.egressClient(), Clock: s.clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, badErr := bad.Stat(t.Context(), name)
	if !errors.Is(badErr, domain.ErrAccessDenied) {
		t.Errorf("Stat with a wrong secret = %v, want %v", badErr, domain.ErrAccessDenied)
	}
	// An endpoint whose certificate is not trusted: no roots at all.
	other, err := backups3.Open(backups3.Config{
		Destination: s.destination(kms, nil, backup.LockNone), Secrets: sealed.KMS{KMS: kms},
		Client: s.egressTrusting(x509.NewCertPool()), Clock: s.clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, untrustedErr := other.Stat(t.Context(), name)
	if !errors.Is(untrustedErr, domain.ErrUnavailable) {
		t.Errorf("Stat of an untrusted endpoint = %v, want %v", untrustedErr, domain.ErrUnavailable)
	}

	var logged bytes.Buffer
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("repository", "repo", r, "err", badErr)
	shown := []string{
		fmt.Sprint(r), fmt.Sprintf("%+v", r), fmt.Sprintf("%#v", r), fmt.Sprintf("%#v", bad),
		badErr.Error(), untrustedErr.Error(), logged.String(),
	}
	for _, text := range shown {
		for _, hidden := range []string{string(s.key), string(wrong), bucketName, prefix, name, testHost} {
			if strings.Contains(text, hidden) {
				t.Errorf("%q shows %q", text, hidden)
			}
		}
	}
	for _, sent := range s.sent() {
		if bytes.Contains(sent, s.key) || bytes.Contains(sent, wrong) {
			t.Errorf("a request carries the secret: %.200s", sent)
		}
	}
}

// TestOpen refuses what is no s3 destination of its rules, naming no more
// than the destination's name.
func TestOpen(t *testing.T) {
	t.Parallel()
	s := newSite(t, false)
	kms := newKMS(t)
	good := s.destination(kms, nil, backup.LockNone)
	fs := backup.Destination{Name: "tape", Kind: backup.KindFilesystem, Purpose: backup.PurposeData, Dir: "tape"}
	broken := good
	broken.Bucket = "Not A Bucket"
	for _, tc := range []struct {
		name string
		cfg  backups3.Config
	}{
		{"filesystem", backups3.Config{Destination: fs, Secrets: sealed.KMS{KMS: kms}, Client: s.egressClient()}},
		{"no opener", backups3.Config{Destination: good, Client: s.egressClient()}},
		{"no client", backups3.Config{Destination: good, Secrets: sealed.KMS{KMS: kms}}},
		{"invalid", backups3.Config{Destination: broken, Secrets: sealed.KMS{KMS: kms}, Client: s.egressClient()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := backups3.Open(tc.cfg); err == nil || strings.Contains(err.Error(), testHost) {
				t.Errorf("Open = %v", err)
			}
		})
	}
}

// TestAWriteFoundPresentIsGivenItsRetention: an object an earlier Put left
// without its retention (a stream whose retention did not take) is given it
// when the name is written again.
func TestAWriteFoundPresentIsGivenItsRetention(t *testing.T) {
	t.Parallel()
	s := newSite(t, true)
	r := s.repository(backup.LockGovernance)
	name := chunk(t, "left bare")
	if status, body := s.root(http.MethodPut, "/"+bucketName+"/"+prefix+"/"+repo.Root+"/"+name, nil, []byte("sealed")); status != http.StatusOK {
		t.Fatalf("put = %d %s", status, body)
	}
	if created, err := r.Put(t.Context(), name, strings.NewReader("sealed"), 6); err != nil || created {
		t.Fatalf("Put of a present name = %v, %v; want false, nil", created, err)
	}
	info, err := r.Stat(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	if want := siteNow.Add(7 * 24 * time.Hour); !info.RetainUntil.Equal(want) {
		t.Errorf("retention = %v, want %v", info.RetainUntil, want)
	}
}

// scriptedObject is one version an endpoint scripted by a test keeps.
type scriptedObject struct {
	id        string
	marker    bool
	legalHold bool
}

// TestDeleteMeetsMarkersAndHolds: a delete marker hiding older versions is
// deleted by its version ID and the versions after it; a refusal under a
// legal hold is a lock, one without a hold or retention a denial.
func TestDeleteMeetsMarkersAndHolds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		versions []scriptedObject // the newest last
		want     error
		left     int
	}{
		{"marker over versions", []scriptedObject{{id: "v1"}, {id: "v2"}, {id: "m1", marker: true}}, nil, 0},
		{"marker alone", []scriptedObject{{id: "m1", marker: true}}, nil, 0},
		{"legal hold", []scriptedObject{{id: "v1", legalHold: true}}, domain.ErrObjectLocked, 1},
		{"held under a marker", []scriptedObject{{id: "v1", legalHold: true}, {id: "m1", marker: true}}, domain.ErrObjectLocked, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newSite(t, false)
			r := s.repository(backup.LockNone)
			versions := append([]scriptedObject(nil), tc.versions...)
			var mu sync.Mutex
			s.mu.Lock()
			s.script = func(w http.ResponseWriter, req *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch req.Method {
				case http.MethodHead:
					if len(versions) == 0 {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					top := versions[len(versions)-1]
					w.Header().Set("X-Amz-Version-Id", top.id)
					if top.marker {
						w.Header().Set("X-Amz-Delete-Marker", "true")
						w.WriteHeader(http.StatusNotFound)
						return
					}
					if top.legalHold {
						w.Header().Set("X-Amz-Object-Lock-Legal-Hold", "ON")
					}
					w.Header().Set("Content-Length", "1")
					w.WriteHeader(http.StatusOK)
				case http.MethodDelete:
					id := req.URL.Query().Get("versionId")
					for i, v := range versions {
						if v.id != id {
							continue
						}
						if v.legalHold {
							w.WriteHeader(http.StatusForbidden)
							_, _ = fmt.Fprint(w, "<Error><Code>AccessDenied</Code></Error>")
							return
						}
						versions = append(versions[:i], versions[i+1:]...)
						w.WriteHeader(http.StatusNoContent)
						return
					}
					w.WriteHeader(http.StatusNoContent)
				default:
					w.WriteHeader(http.StatusNotImplemented)
				}
			}
			s.mu.Unlock()
			if err := r.Delete(t.Context(), chunk(t, "x")); !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
				t.Errorf("Delete = %v, want %v", err, tc.want)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(versions) != tc.left {
				t.Errorf("left %v, want %d versions", versions, tc.left)
			}
		})
	}
}

// TestADenialWithoutAHoldIsADenial: a 403 for a version with neither a
// retention nor a legal hold is not taken for a lock.
func TestADenialWithoutAHoldIsADenial(t *testing.T) {
	t.Parallel()
	s := newSite(t, false)
	r := s.repository(backup.LockNone)
	s.mu.Lock()
	s.script = func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodHead {
			w.Header().Set("X-Amz-Version-Id", "v1")
			w.Header().Set("Content-Length", "1")
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, "<Error><Code>AccessDenied</Code></Error>")
	}
	s.mu.Unlock()
	if err := r.Delete(t.Context(), chunk(t, "x")); !errors.Is(err, domain.ErrAccessDenied) {
		t.Errorf("Delete = %v, want %v", err, domain.ErrAccessDenied)
	}
}
