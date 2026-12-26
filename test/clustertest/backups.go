//go:build integration || chaos

package clustertest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// What the tests of backups share (ADR-0058, PLAN BQ.28, BQ.29): a cluster
// whose nodes share a backup directory and trust a second deployment - a
// standalone node with a bucket under Object Lock - as an s3 destination;
// the management API asked as root; and the waits for a backup and a
// restore to end.

const (
	// BackupDirPath is where every node of a BackupRig mounts the backup
	// directory "shared" - the path the image makes, so that the volume
	// takes the owner the nodes run as.
	BackupDirPath = "/var/lib/cactusfs/backup/shared"
	// BackupDestName is the name the destination deployment is reached
	// under.
	BackupDestName = "backup-dest"
	// BackupDestBucket is the destination deployment's bucket, under
	// Object Lock.
	BackupDestBucket = "cactusfs-backups"
)

// BackupRig is a cluster with a backup directory and a destination
// deployment.
type BackupRig struct {
	*Cluster
	// Dest is the destination deployment.
	Dest *Standalone
}

// StartBackupRig starts the destination deployment on the cluster's network,
// then the cluster - its nodes declaring the directory "shared" - and makes
// the destination's bucket, with Object Lock. opts adds to that. A
// destination is trusted through its own ca_pem (S3Destination), not the
// nodes' roots.
func StartBackupRig(t *testing.T, opts Options) *BackupRig {
	t.Helper()
	opts.SharedVolumes = append(opts.SharedVolumes, SharedVolume{Name: "backup", Path: BackupDirPath})
	return startBackupRig(t, opts, map[string]string{"CACTUSFS_BACKUP_DIR": "shared=" + BackupDirPath})
}

// StartBackupDestRig is StartBackupRig without the backup directory: only
// the destination deployment. A node of a release
// before backups (a rolling upgrade's) is told nothing it does not know.
func StartBackupDestRig(t *testing.T, opts Options) *BackupRig {
	t.Helper()
	return startBackupRig(t, opts, nil)
}

// startBackupRig starts the destination, then the cluster with env added
// to its nodes' and opts', and makes the destination's bucket.
func startBackupRig(t *testing.T, opts Options, env map[string]string) *BackupRig {
	t.Helper()
	rig := &BackupRig{}
	prepare := opts.Prepare
	opts.Prepare = func(c *Cluster) {
		rig.Dest = StartStandalone(t, c.Network(), BackupDestName)
		if prepare != nil {
			prepare(c)
		}
	}
	all := map[string]string{}
	for k, v := range env {
		all[k] = v
	}
	for k, v := range opts.Env {
		all[k] = v
	}
	opts.Env = all
	rig.Cluster = Start(t, opts)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if _, err := rig.Dest.S3().CreateBucket(ctx, &s3.CreateBucketInput{
		Bucket: aws.String(BackupDestBucket), ObjectLockEnabledForBucket: aws.Bool(true),
	}); err != nil {
		t.Fatalf("the destination's bucket: %v", err)
	}
	return rig
}

// BackupVolume returns the engine's name of the backup directory the nodes
// share.
func (r *BackupRig) BackupVolume() string {
	return r.SharedVolume("backup")
}

// S3Destination is the body of a PUT of an s3 destination at the
// destination deployment, below prefix, for purpose: its endpoint verified
// against the CA that issued the destination's certificate (ca_pem).
func (r *BackupRig) S3Destination(purpose, prefix string, lockDays int) map[string]any {
	body := map[string]any{
		"kind": "s3", "purpose": purpose, "endpoint": "https://" + BackupDestName + ":9000", "region": "us-east-1",
		"bucket": BackupDestBucket, "prefix": prefix, "access_key_id": r.Dest.AccessKey, "secret_key": r.Dest.SecretKey,
		"ca_pem": string(r.Dest.CAPEM),
	}
	if lockDays > 0 {
		body["object_lock"] = map[string]any{"mode": "GOVERNANCE", "days": lockDays}
	}
	return body
}

// Root returns the headers root authenticates to the management API with.
func (c *Cluster) Root() map[string]string {
	return map[string]string{"Authorization": "Bearer " + c.AccessKey + ":" + c.SecretKey}
}

// adminCallTimeout bounds one request of AdminJSON: a node killed or cut
// off by a test does not hold up a wait that asks the others.
const adminCallTimeout = 15 * time.Second

// AdminJSON sends one request to the management API of a node as root and
// returns the status and the body. A body is sent as JSON; a POST without
// one says it is JSON too. It waits at most adminCallTimeout.
func (c *Cluster) AdminJSON(ctx context.Context, id, method, path string, body any) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, adminCallTimeout)
	defer cancel()
	var reader io.Reader = http.NoBody
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://"+id+":9001/api/v1"+path, reader)
	if err != nil {
		return 0, nil, err
	}
	for k, v := range c.Root() {
		req.Header.Set(k, v)
	}
	if method != http.MethodGet {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.Admin(id).Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%s %s through %s: %w", method, path, id, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	return resp.StatusCode, data, err
}

// MustAdmin is AdminJSON through the nodes in turn until one answers want,
// within two minutes, decoding the answer into out when out is not nil. A
// node that is down or answers 503 is asked again; another status fails
// the test. The body of an answer that holds a recovery key is not shown.
func (c *Cluster) MustAdmin(ctx context.Context, t *testing.T, method, path string, body any, want int, out any) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for attempt := 0; ; attempt++ {
		id := Nodes[attempt%len(Nodes)]
		status, data, err := c.AdminJSON(ctx, id, method, path, body)
		switch {
		case err == nil && status == want:
			if out != nil {
				if err := json.Unmarshal(data, out); err != nil {
					t.Fatalf("%s %s: %v", method, path, err)
				}
			}
			return
		case err == nil && status != http.StatusServiceUnavailable:
			t.Fatalf("%s %s through %s = %d, want %d: %s", method, path, id, status, want, shownBackup(data))
		case time.Now().After(deadline):
			t.Fatalf("%s %s: no node answered %d within two minutes (last: %d, %v, %s)", method, path, want, status, err, shownBackup(data))
		}
		time.Sleep(time.Second)
	}
}

// shownBackup is a body as a message may show it: never one that holds a
// recovery key or a secret.
func shownBackup(body []byte) string {
	if bytes.Contains(body, []byte("recovery_key")) {
		return "(a body that holds a recovery key, not shown)"
	}
	return Shown(body)
}

// BackupRun is what a test reads of a backup.
type BackupRun struct {
	ID              string         `json:"id"`
	Plan            string         `json:"plan"`
	State           string         `json:"state"`
	Phase           string         `json:"phase"`
	Holder          string         `json:"holder"`
	Class           string         `json:"class"`
	CutTime         time.Time      `json:"cut_time"`
	CancelRequested bool           `json:"cancel_requested"`
	Stats           map[string]int `json:"stats"`
	VerifiedMode    string         `json:"verified_mode"`
	VerifyClass     string         `json:"verify_class"`
}

// Restore is what a test reads of a restore.
type Restore struct {
	ID     string         `json:"id"`
	Backup string         `json:"backup"`
	State  string         `json:"state"`
	Holder string         `json:"holder"`
	Class  string         `json:"class"`
	Stats  map[string]int `json:"stats"`
}

// RunNow starts a backup of a plan by hand and returns it.
func (c *Cluster) RunNow(ctx context.Context, t *testing.T, plan string) BackupRun {
	t.Helper()
	var run BackupRun
	c.MustAdmin(ctx, t, http.MethodPost, "/backup/plans/"+plan+"/run", nil, http.StatusAccepted, &run)
	return run
}

// WaitBackup waits until a backup has ended, through any node that
// answers, and returns it as it ended.
func (c *Cluster) WaitBackup(ctx context.Context, t *testing.T, id string, within time.Duration) BackupRun {
	t.Helper()
	var run BackupRun
	c.Eventually("backup "+id+" to end", within, func() bool {
		for _, node := range Nodes {
			status, data, err := c.AdminJSON(ctx, node, http.MethodGet, "/backups/"+id, nil)
			if err == nil && status == http.StatusOK && json.Unmarshal(data, &run) == nil {
				return run.State != "queued" && run.State != "running"
			}
		}
		return false
	})
	return run
}

// WaitRestore waits until a restore has ended and returns it as it ended.
func (c *Cluster) WaitRestore(ctx context.Context, t *testing.T, id string, within time.Duration) Restore {
	t.Helper()
	var r Restore
	c.Eventually("restore "+id+" to end", within, func() bool {
		for _, node := range Nodes {
			status, data, err := c.AdminJSON(ctx, node, http.MethodGet, "/restores/"+id, nil)
			if err == nil && status == http.StatusOK && json.Unmarshal(data, &r) == nil {
				return r.State != "running"
			}
		}
		return false
	})
	return r
}

// OfflineKeyFile is where OfflineCLI puts the recovery key it is given.
const OfflineKeyFile = "/tmp/recovery-key"

// OfflineCLI runs "cactusfs backup <args>" in a container of the product
// image that has the backup directory the nodes share mounted read-only at
// BackupDirPath and the recovery key in the file OfflineKeyFile (0600,
// as the CLI requires; the container runs as root, its owner). It returns
// the exit code and what the command printed. The key is in no output.
func (r *BackupRig) OfflineCLI(t *testing.T, recoveryKey string, args ...string) (int, string) {
	t.Helper()
	img, err := image(t.Context())
	if err != nil {
		t.Fatalf("product image: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	ctr, err := testcontainers.Run(ctx, img,
		testcontainers.WithCmd(append([]string{"backup"}, args...)...),
		testcontainers.WithConfigModifier(func(cfg *container.Config) { cfg.User = "0:0" }),
		testcontainers.WithFiles(testcontainers.ContainerFile{
			Reader: strings.NewReader(recoveryKey + "\n"), ContainerFilePath: OfflineKeyFile, FileMode: 0o600,
		}),
		testcontainers.WithMounts(testcontainers.ContainerMount{
			Source: testcontainers.GenericVolumeMountSource{Name: r.BackupVolume()}, Target: BackupDirPath, ReadOnly: true,
		}),
		testcontainers.WithWaitStrategy(wait.ForExit().WithExitTimeout(2*time.Minute)),
	)
	if ctr != nil {
		defer func() { _ = ctr.Terminate(context.WithoutCancel(ctx)) }()
	}
	if err != nil {
		t.Fatalf("cactusfs backup %v: %v", args, err)
	}
	state, err := ctr.State(ctx)
	if err != nil {
		t.Fatalf("cactusfs backup %v: %v", args, err)
	}
	out := logsOf(ctx, ctr)
	if strings.Contains(out, recoveryKey) {
		t.Fatalf("cactusfs backup %v printed the recovery key", args)
	}
	return state.ExitCode, out
}
