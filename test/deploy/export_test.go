//go:build deployscript

package deploy_test

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestExportSettings (PLAN AS.12, ADR-0050): the EXPORT_* keys of the
// exporter are validated whatever the target, refused when they are said
// without EXPORT=yes, and EXPORT=yes is refused on a Docker target, where
// the exporter is the compose profile export run by hand.
func TestExportSettings(t *testing.T) {
	cases := []struct{ name, env, want string }{
		{"export prefix without its slash", "EXPORT_PREFIX=export", "EXPORT_PREFIX=export: must end with '/'"},
		{"export prefix from the root", "EXPORT_PREFIX=/export/", "EXPORT_PREFIX=/export/: must not begin with '/'"},
		{"export prefix with a space", "EXPORT_PREFIX=my export/", "EXPORT_PREFIX=my export/: may hold"},
		{"export interval too short", "EXPORT_INTERVAL=5s", "EXPORT_INTERVAL=5s: must be at least 10s"},
		{"export interval of two units", "EXPORT_INTERVAL=1h30m", "EXPORT_INTERVAL=1h30m: must be 0"},
		{"export interval in days", "EXPORT_INTERVAL=1d", "EXPORT_INTERVAL=1d: must be 0"},
		{"export bucket in upper case", "EXPORT_BUCKET=Staging", "EXPORT_BUCKET=Staging: may hold"},
		{"export key ID", "EXPORT_ACCESS_KEY_ID=AK-1", "EXPORT_ACCESS_KEY_ID=AK-1: may hold"},
		{"export yes or no", "EXPORT=true", "EXPORT=true: must be one of: yes no"},
		{"export without its bucket", "EXPORT=yes", "EXPORT=yes needs EXPORT_BUCKET"},
		{"export settings without export", "EXPORT_BUCKET=staging", "EXPORT_BUCKET is set and EXPORT is not yes"},
		{"export claim without export", "EXPORT_CLAIM=share", "EXPORT_CLAIM is set and EXPORT is not yes"},
		{"export claim not a name", "EXPORT=yes\nEXPORT_CLAIM=Share_1", "EXPORT_CLAIM=Share_1: must be lower-case letters"},
		{"export secret file missing", "EXPORT_SECRET_FILE=/nonexistent/secret", "EXPORT_SECRET_FILE=/nonexistent/secret: is not a file"},
	}
	eachShell(t, func(t *testing.T, r *rig) {
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				t.Parallel()
				res := r.fresh(t).withEnv("KMS=local\n"+c.env+"\n", statusDD...)
				res.want(t, 2, c.want)
				if len(res.calls) != 0 {
					t.Fatalf("refused settings still ran %v", res.calls)
				}
			})
		}
		secret := r.envFile("export-secret", "the exporter's secret")
		export := "KMS=local\nEXPORT=yes\nEXPORT_BUCKET=staging\nEXPORT_ACCESS_KEY_ID=AKEXPORTER\nEXPORT_SECRET_FILE=" + secret + "\n"
		// On a Docker target the exporter is not run by the script.
		r.withEnv(export, statusDD...).want(t, 2, "EXPORT=yes runs the exporter on Kubernetes")
		// The secret's value is never shown; its file is.
		res := r.withEnv(export+"EXPORT_CLAIM=share\n", "--docker", "k3s", "--status", "--dry-run")
		res.want(t, statusDone)
		res.setting(t, "EXPORT_SECRET_FILE", secret, "file")
		if strings.Contains(res.output(), "the exporter's secret") {
			t.Error("the secret of the exporter's key is in the output")
		}
	})
}

// TestExportValues (PLAN AS.12): on Kubernetes EXPORT=yes is the chart's
// exporter - by the Service's name, with the key's ID, its secret and the CA
// of the S3 certificate in Secrets of their own - and EXPORT_CLAIM is
// required; without EXPORT the exporter is off.
func TestExportValues(t *testing.T) {
	eachShell(t, func(t *testing.T, r *rig) {
		secret := r.envFile("export-secret", "the exporter's secret")
		base := "DEPLOY_TARGET=k8s\nK8S_CONTEXT=prod\nKMS=local\nK8S_S3_ALLOW_FROM=192.0.2.0/24\nK8S_NAMESPACE=store\n"
		export := "EXPORT=yes\nEXPORT_BUCKET=staging\nEXPORT_PREFIX=export/\nEXPORT_INTERVAL=5m\nEXPORT_ACCESS_KEY_ID=AKEXPORTER\nEXPORT_SECRET_FILE=" + secret + "\n"
		values := filepath.Join(r.dir, "values.yaml")
		call := fmt.Sprintf("k8s_values '%s' 1 machine-1 '%s'", values, testImage)

		res := r.k8s(base, call, false)
		res.want(t, 0)
		if got := read(t, values); !strings.Contains(got, "exporter: {enabled: false}\n") {
			t.Errorf("the exporter is not off without EXPORT:\n%s", got)
		}

		res = r.k8s(base+export, call, false)
		res.want(t, 2, "EXPORT=yes on Kubernetes needs EXPORT_CLAIM")

		res = r.k8s(base+export+"EXPORT_CLAIM=share\n", call, false)
		res.want(t, 0)
		want := "exporter:\n  enabled: true\n  endpoint: 'https://cactusfs.store.svc:9000'\n  bucket: 'staging'\n  prefix: 'export/'\n" +
			"  interval: '5m'\n  claimName: 'share'\n  accessKeyID: 'AKEXPORTER'\n  secretName: 'cactusfs-exporter'\n  caSecret: 'cactusfs-exporter-ca'\n"
		got := read(t, values)
		if !strings.Contains(got, want) {
			t.Errorf("the values do not hold\n%s\nthey are:\n%s", want, got)
		}
		if strings.Contains(got, "the exporter's secret") {
			t.Error("the values hold the secret")
		}

		// The Secrets: the operator's file of the key's secret, which may be
		// replaced, and the CA the development certificate was made by.
		res = r.k8s(base+export+"EXPORT_CLAIM=share\n", "STATE=/state; k8s_secret_list", false)
		res.want(t, 0)
		list := res.output()
		for _, line := range []string{
			"cactusfs-exporter\tOpaque\tsecret\trotate\t" + secret,
			"cactusfs-exporter-ca\tOpaque\tca.crt\tkeep\t/state/config/s3-ca.pem",
		} {
			if !strings.Contains(list, line) {
				t.Errorf("the Secrets do not list %q:\n%s", line, list)
			}
		}
		res = r.k8s(base, "STATE=/state; k8s_secret_list", false)
		res.want(t, 0)
		if strings.Contains(res.output(), "exporter") {
			t.Errorf("a Secret of the exporter without EXPORT:\n%s", res.output())
		}
	})
}
