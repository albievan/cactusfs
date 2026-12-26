package backup_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain/backup"
	"github.com/albievan/cactusfs/internal/domain/iam"
)

func secret() iam.SealedSecret {
	return iam.SealedSecret{KMSKeyID: "k", WrappedKey: []byte{1}, Nonce: []byte{2}, Ciphertext: []byte{3}}
}

func s3Destination(name string, purpose backup.Purpose) backup.Destination {
	return backup.Destination{
		Name: name, Kind: backup.KindS3, Purpose: purpose, Endpoint: "https://backup.example.com",
		Region: "us-east-1", Bucket: "backups", Prefix: name, AccessKeyID: "AKIAEXAMPLE", Secret: secret(),
	}
}

// framedPEM is framed as a block of a certificate: what Validate asks.
// Whether it is one is the use case's to ask (delivery.CheckCA).
const framedPEM = "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"

func dirDestination(name string, purpose backup.Purpose) backup.Destination {
	return backup.Destination{Name: name, Kind: backup.KindFilesystem, Purpose: purpose, Dir: name}
}

func TestCheckEndpoint(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in, want string
	}{
		{"https://backup.example.com", "https://backup.example.com"},
		{"https://Backup.Example.COM/", "https://backup.example.com"},
		{"https://backup.example.com:443", "https://backup.example.com"},
		{"https://backup.example.com:9000", "https://backup.example.com:9000"},
		{"https://10.0.0.5:9000", "https://10.0.0.5:9000"},
		{"https://[::1]:9000", "https://[::1]:9000"},
		{"https://[2001:db8::1]", "https://[2001:db8::1]"},
		{"http://backup.example.com", ""},
		{"backup.example.com", ""},
		{"https://user:pass@backup.example.com", ""},
		{"https://backup.example.com/bucket", ""},
		{"https://backup.example.com?x=1", ""},
		{"https://backup.example.com#f", ""},
		{"https://backup.example.com:0", ""},
		{"https://backup.example.com:70000", ""},
		{"https://backup.example.com:", ""},
		{"https://0.0.0.0", ""},
		{"https://[ff02::1]", ""},
		{"https://[fe80::1%25en0]", ""},
		{"https://bad host", ""},
		{"https://under_score.example.com", "https://under_score.example.com"},
		{"https://example.123", ""},
		{"https://ex!ample.com", ""},
		{"https://" + strings.Repeat("a", 64) + ".com", ""},
		{"https://a\\b", ""},
		{"", ""},
		{"https://" + strings.Repeat("a.", 1100), ""},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()
			got, err := backup.CheckEndpoint(tt.in)
			if got != tt.want || (err == nil) != (tt.want != "") {
				t.Fatalf("CheckEndpoint = %q, %v; want %q", got, err, tt.want)
			}
			if err != nil {
				if !errors.Is(err, backup.ErrInvalid) {
					t.Errorf("%v is not ErrInvalid", err)
				}
				if tt.in != "" && strings.Contains(err.Error(), tt.in) {
					t.Errorf("the error repeats the endpoint: %v", err)
				}
			}
		})
	}
}

func TestDestinationValidate(t *testing.T) {
	t.Parallel()
	with := func(d backup.Destination, change func(*backup.Destination)) backup.Destination {
		change(&d)
		return d
	}
	good := s3Destination("offsite", backup.PurposeData)
	dir := dirDestination("vault", backup.PurposeConfig)
	tests := []struct {
		name string
		d    backup.Destination
		ok   bool
	}{
		{"s3", good, true},
		{"filesystem", dir, true},
		{"locked governance", with(good, func(d *backup.Destination) { d.Lock, d.LockDays = backup.LockGovernance, 30 }), true},
		{"locked compliance", with(good, func(d *backup.Destination) { d.Lock, d.LockDays = backup.LockCompliance, 3650 }), true},
		{"a repository", with(good, func(d *backup.Destination) { d.RepoID = strings.Repeat("ab", 16) }), true},
		{"no prefix", with(good, func(d *backup.Destination) { d.Prefix = "" }), true},
		{"a deep prefix", with(good, func(d *backup.Destination) { d.Prefix = "site-a/Cluster_1/v.2" }), true},
		{"a bad name", with(good, func(d *backup.Destination) { d.Name = "Off Site" }), false},
		{"a name ending in a hyphen", with(good, func(d *backup.Destination) { d.Name = "off-" }), false},
		{"a long name", with(good, func(d *backup.Destination) { d.Name = strings.Repeat("a", 64) }), false},
		{"no kind", with(good, func(d *backup.Destination) { d.Kind = "nfs" }), false},
		{"no purpose", with(good, func(d *backup.Destination) { d.Purpose = "" }), false},
		{"a bad repository", with(good, func(d *backup.Destination) { d.RepoID = "ABCD" }), false},
		{"a slot of its repository", with(good, func(d *backup.Destination) {
			d.RepoID, d.Slot = strings.Repeat("ab", 16), strings.Repeat("cd", 32)
		}), true},
		{"a slot without a repository", with(good, func(d *backup.Destination) { d.RepoID, d.Slot = "", strings.Repeat("cd", 32) }), false},
		{"a short slot", with(good, func(d *backup.Destination) { d.RepoID, d.Slot = strings.Repeat("ab", 16), "cd" }), false},
		{"http", with(good, func(d *backup.Destination) { d.Endpoint = "http://x.example.com" }), false},
		{"not normal", with(good, func(d *backup.Destination) { d.Endpoint = "https://X.example.com/" }), false},
		{"a bad region", with(good, func(d *backup.Destination) { d.Region = "US East" }), false},
		{"a bad bucket", with(good, func(d *backup.Destination) { d.Bucket = "Backups" }), false},
		{"an IP bucket", with(good, func(d *backup.Destination) { d.Bucket = "10.0.0.1" }), false},
		{"a prefix with ..", with(good, func(d *backup.Destination) { d.Prefix = "a/../b" }), false},
		{"a prefix with a slash at its end", with(good, func(d *backup.Destination) { d.Prefix = "a/" }), false},
		{"a prefix with a space", with(good, func(d *backup.Destination) { d.Prefix = "a b" }), false},
		{"a long prefix", with(good, func(d *backup.Destination) { d.Prefix = strings.Repeat("a", 513) }), false},
		{"no access key", with(good, func(d *backup.Destination) { d.AccessKeyID = "" }), false},
		{"no secret", with(good, func(d *backup.Destination) { d.Secret = iam.SealedSecret{} }), false},
		{"half a secret", with(good, func(d *backup.Destination) { d.Secret.Nonce = nil }), false},
		{"a huge secret", with(good, func(d *backup.Destination) { d.Secret.Ciphertext = make([]byte, 9<<10) }), false},
		{"a directory on s3", with(good, func(d *backup.Destination) { d.Dir = "x" }), false},
		{"days without a mode", with(good, func(d *backup.Destination) { d.LockDays = 3 }), false},
		{"a mode without days", with(good, func(d *backup.Destination) { d.Lock = backup.LockGovernance }), false},
		{"too many days", with(good, func(d *backup.Destination) { d.Lock, d.LockDays = backup.LockGovernance, 36501 }), false},
		{"a bad mode", with(good, func(d *backup.Destination) { d.Lock, d.LockDays = "LEGAL", 3 }), false},
		{"a path for a directory", with(dir, func(d *backup.Destination) { d.Dir = "/var/backups" }), false},
		{"a directory with an endpoint", with(dir, func(d *backup.Destination) { d.Endpoint = "https://x.example.com" }), false},
		{"a directory with a secret", with(dir, func(d *backup.Destination) { d.Secret = secret() }), false},
		{"a directory locked", with(dir, func(d *backup.Destination) { d.Lock, d.LockDays = backup.LockGovernance, 1 }), false},
		{"certificates", with(good, func(d *backup.Destination) { d.CAPEM = []byte(framedPEM) }), true},
		{"certificates that are no PEM", with(good, func(d *backup.Destination) { d.CAPEM = []byte("not a certificate") }), false},
		{"a key for certificates", with(good, func(d *backup.Destination) {
			d.CAPEM = []byte("-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n")
		}), false},
		{"too many certificates", with(good, func(d *backup.Destination) {
			d.CAPEM = []byte(strings.Repeat(framedPEM, 64<<10/len(framedPEM)+1))
		}), false},
		{"a directory with certificates", with(dir, func(d *backup.Destination) { d.CAPEM = []byte(framedPEM) }), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.d.Validate()
			if (err == nil) != tt.ok {
				t.Fatalf("Validate = %v", err)
			}
			if err != nil && !errors.Is(err, backup.ErrInvalid) {
				t.Errorf("%v is not ErrInvalid", err)
			}
		})
	}
}

func TestSameRepository(t *testing.T) {
	t.Parallel()
	a := s3Destination("a", backup.PurposeData)
	b := s3Destination("b", backup.PurposeConfig)
	nested := b
	nested.Prefix = "a/config"
	root := b
	root.Prefix = ""
	sibling := b
	sibling.Prefix = "ab"
	otherBucket := b
	otherBucket.Prefix, otherBucket.Bucket = "a", "other"
	tests := []struct {
		name string
		x, y backup.Destination
		same bool
	}{
		{"other prefixes", a, b, false},
		{"one within the other", a, nested, true},
		{"the root holds every prefix", a, root, true},
		{"a sibling that shares letters", a, sibling, false},
		{"another bucket", a, otherBucket, false},
		{"one directory", dirDestination("x", backup.PurposeData), dirDestination("x", backup.PurposeConfig), true},
		{"two directories", dirDestination("x", backup.PurposeData), dirDestination("y", backup.PurposeConfig), false},
		{"two kinds", a, dirDestination("a", backup.PurposeData), false},
	}
	for _, tt := range tests {
		if backup.SameRepository(tt.x, tt.y) != tt.same || backup.SameRepository(tt.y, tt.x) != tt.same {
			t.Errorf("%s: SameRepository != %v", tt.name, tt.same)
		}
	}
}

func TestAdmitDestination(t *testing.T) {
	t.Parallel()
	var full []backup.Destination
	for i := range backup.MaxDestinations {
		full = append(full, dirDestination(fmt.Sprintf("d%d", i), backup.PurposeData))
	}
	plans := []backup.Plan{{Name: "p", DataDestination: "d0", ConfigDestination: "c"}}
	changedPurpose := dirDestination("d0", backup.PurposeConfig)
	tests := []struct {
		name   string
		stored []backup.Destination
		plans  []backup.Plan
		d      backup.Destination
		want   error
	}{
		{"the first", nil, nil, s3Destination("a", backup.PurposeData), nil},
		{"invalid", nil, nil, dirDestination("A", backup.PurposeData), backup.ErrInvalid},
		{"too many", full, nil, dirDestination("new", backup.PurposeData), backup.ErrTooMany},
		{"a replacement within the bound", full, nil, dirDestination("d3", backup.PurposeData), nil},
		{"into another's directory", full[:2], nil, func() backup.Destination {
			d := dirDestination("new", backup.PurposeData)
			d.Dir = "d1"
			return d
		}(), backup.ErrInvalid},
		{"a purpose changed under a plan", full[:2], plans, changedPurpose, backup.ErrInUse},
		{"a purpose changed with no plan", full[:2], nil, changedPurpose, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := backup.AdmitDestination(tt.stored, tt.plans, tt.d)
			if !errors.Is(err, tt.want) || (tt.want == nil) != (err == nil) {
				t.Errorf("AdmitDestination = %v, want %v", err, tt.want)
			}
		})
	}
	if err := backup.RemoveDestination(plans, "c"); !errors.Is(err, backup.ErrInUse) {
		t.Errorf("RemoveDestination of one in use = %v", err)
	}
	if err := backup.RemoveDestination(plans, "x"); err != nil {
		t.Errorf("RemoveDestination = %v", err)
	}
}

func TestNamesAndResources(t *testing.T) {
	t.Parallel()
	if backup.DestinationResource("x") != "backup-destination/x" || backup.PlanResource("p") != "backup-plan/p" ||
		backup.RunResource("r") != "backup/r" || backup.RestoreResource("s") != "restore/s" {
		t.Error("resources")
	}
	if string(backup.SecretAAD("x")) != "cactusfs-backup-destination:x" {
		t.Error("SecretAAD")
	}
	for name, ok := range map[string]bool{"a": true, "a-b": true, "0a": true, "-a": false, "": false, "a_b": false} {
		if backup.ValidName(name) != ok {
			t.Errorf("ValidName(%q) != %v", name, ok)
		}
	}
	for name, ok := range map[string]bool{
		"abc": true, "a.b.c": true, "ab": false, "a..b": false, "-ab": false, "ab-": false, "a_b": false,
		"192.168.1.1": false, strings.Repeat("a", 64): false,
	} {
		if backup.ValidBucketName(name) != ok {
			t.Errorf("ValidBucketName(%q) != %v", name, ok)
		}
	}
	if !backup.ValidRepoID(strings.Repeat("0f", 16)) || backup.ValidRepoID(strings.Repeat("0F", 16)) {
		t.Error("ValidRepoID")
	}
	for _, k := range []backup.DestinationKind{backup.KindS3, backup.KindFilesystem} {
		if !k.Valid() {
			t.Errorf("%s not valid", k)
		}
	}
}
