package delivery_test

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
)

func reportItems(n int) []delivery.ReportItem {
	items := make([]delivery.ReportItem, n)
	for i := range items {
		items[i] = delivery.ReportItem{Seq: delivery.Seq{Index: uint64(10 + i/2), Row: uint16(i % 2)}, Attempts: 1, Status: delivery.Status2xx}
	}
	return items
}

func TestAckReportValidate(t *testing.T) {
	t.Parallel()
	valid := func() delivery.AckReport {
		return delivery.AckReport{Node: "node-1", Mode: delivery.ReportEach, Items: []delivery.ReportItem{
			{Seq: delivery.Seq{Index: 5}, Attempts: 1, Status: delivery.Status2xx},
			{Seq: delivery.Seq{Index: 5, Row: 1}, Attempts: 3, Class: delivery.ClassRejected, Status: delivery.Status4xx},
			{Seq: delivery.Seq{Index: 9}, Attempts: 0, Class: delivery.ClassSSEC},
			{Seq: delivery.Seq{Index: 10}, Attempts: 2, Status: delivery.StatusAck},
			{Seq: delivery.Seq{Index: 11}, Attempts: 7, Class: "a_class_of_a_newer_release", Status: delivery.Status5xx},
		}}
	}
	change := func(edit func(*delivery.AckReport)) delivery.AckReport {
		r := valid()
		edit(&r)
		return r
	}
	tests := []struct {
		name   string
		report delivery.AckReport
		valid  bool
	}{
		{"valid", valid(), true},
		{"failures mode", change(func(r *delivery.AckReport) { r.Mode = delivery.ReportFailures }), true},
		{"no items", change(func(r *delivery.AckReport) { r.Items = nil }), true},
		{"the most items", change(func(r *delivery.AckReport) { r.Items = reportItems(delivery.MaxAckResults) }), true},
		{"one item too many", change(func(r *delivery.AckReport) { r.Items = reportItems(delivery.MaxAckResults + 1) }), false},
		{"no node", change(func(r *delivery.AckReport) { r.Node = "" }), false},
		{"a node too long", change(func(r *delivery.AckReport) { r.Node = strings.Repeat("n", 64) }), false},
		{"the longest node", change(func(r *delivery.AckReport) { r.Node = strings.Repeat("n", 63) }), true},
		{"a node of other characters", change(func(r *delivery.AckReport) { r.Node = "https://x" }), false},
		{"no mode", change(func(r *delivery.AckReport) { r.Mode = "" }), false},
		{"another mode", change(func(r *delivery.AckReport) { r.Mode = "EACH" }), false},
		{"a zero place", change(func(r *delivery.AckReport) { r.Items[0].Seq = delivery.Seq{} }), false},
		{"places repeated", change(func(r *delivery.AckReport) { r.Items[1].Seq = r.Items[0].Seq }), false},
		{"places going back", change(func(r *delivery.AckReport) { r.Items[2].Seq = delivery.Seq{Index: 4} }), false},
		{"attempts below none", change(func(r *delivery.AckReport) { r.Items[0].Attempts = -1 }), false},
		{"a class of words", change(func(r *delivery.AckReport) { r.Items[0].Class = "dial tcp 10.0.0.1:443" }), false},
		{"a class too long", change(func(r *delivery.AckReport) { r.Items[0].Class = delivery.Class(strings.Repeat("a", 33)) }), false},
		{"an upper-case class", change(func(r *delivery.AckReport) { r.Items[0].Class = "Auth" }), false},
		{"a 3xx status", change(func(r *delivery.AckReport) { r.Items[0].Status = "3xx" }), false},
		{"a status code", change(func(r *delivery.AckReport) { r.Items[0].Status = "404" }), false},
		{"a status of words", change(func(r *delivery.AckReport) { r.Items[0].Status = "Not Found" }), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.report.Validate()
			if (err == nil) != tt.valid || (err != nil && !errors.Is(err, domain.ErrInvalidArgument)) {
				t.Fatalf("Validate = %v, valid wanted: %v", err, tt.valid)
			}
			if err != nil && (strings.Contains(err.Error(), "10.0.0.1") || strings.Contains(err.Error(), "Not Found")) {
				t.Errorf("the refusal repeats what it was given: %v", err)
			}
		})
	}
}

func TestStatusWords(t *testing.T) {
	t.Parallel()
	for hundreds, want := range map[int]string{2: "2xx", 4: "4xx", 5: "5xx", 0: "", 1: "", 3: "", 6: "", -4: "", 404: ""} {
		if got := delivery.StatusWord(hundreds); got != want {
			t.Errorf("StatusWord(%d) = %q, want %q", hundreds, got, want)
		}
	}
	tests := []struct {
		err  error
		want string
	}{
		{nil, ""},
		{errors.New("plain"), ""},
		{delivery.Failed(delivery.ClassConnect, nil), ""},
		{&delivery.Error{Class: delivery.ClassRejected, Status: 4}, "4xx"},
		{fmt.Errorf("wrapped: %w", &delivery.Error{Class: delivery.ClassServer, Status: 5}), "5xx"},
		{&delivery.Error{Class: delivery.ClassRedirect, Status: 3}, ""},
		// Classed again on the way up, as the notifier does: the status of
		// the failure it wraps.
		{delivery.Failed(delivery.ClassRejected, fmt.Errorf("notify: %w", &delivery.Error{Class: delivery.ClassRejected, Status: 4})), "4xx"},
		{delivery.Failed(delivery.ClassTimeout, fmt.Errorf("notify: %w", delivery.Failed(delivery.ClassConnect, errors.New("refused")))), ""},
	}
	for _, tt := range tests {
		if got := delivery.StatusOf(tt.err); got != tt.want {
			t.Errorf("StatusOf(%v) = %q, want %q", tt.err, got, tt.want)
		}
	}
	// The status is told by its word only: the text of a failure is still
	// its class.
	if text := (&delivery.Error{Class: delivery.ClassRejected, Status: 4}).Error(); text != "delivery failed: rejected" {
		t.Errorf("Error() = %q", text)
	}
}

func TestEndpointDetails(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		target delivery.Target
		want   map[string]string
	}{
		{"a webhook with a path", webhook(), map[string]string{"kind": "webhook", "endpoint": "https://" + markEndpoint + ".example.com", "endpoint_path_set": "true"}},
		{"a NATS server", natsTarget(), map[string]string{"kind": "nats", "endpoint": "tls://nats.example.com:4222", "endpoint_path_set": "false"}},
		{
			"an endpoint that holds a path nobody validated",
			delivery.Target{Kind: delivery.KindWebhook, Endpoint: "https://h.example:8443/" + markPath},
			map[string]string{"kind": "webhook", "endpoint": "https://h.example:8443", "endpoint_path_set": "false"},
		},
		{"no endpoint that can be shown", delivery.Target{Kind: delivery.KindWebhook, Endpoint: markPath}, map[string]string{"kind": "webhook", "endpoint": "", "endpoint_path_set": "false"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := delivery.EndpointDetails(tt.target)
			if fmt.Sprint(got) != fmt.Sprint(tt.want) {
				t.Errorf("EndpointDetails = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNotificationRecord(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.FixedZone("x", 3600))
	row := sampleItem()
	nullRow := sampleItem()
	nullRow.Version = object.VersionRef{Null: true}
	noVersion := sampleItem()
	noVersion.Version = object.VersionRef{}
	longKey := sampleItem()
	longKey.Key = strings.Repeat("é", object.MaxKeyLength/2) // 1024 bytes: kept whole
	longerKey := sampleItem()
	longerKey.Key = "a" + strings.Repeat("é", object.MaxKeyLength/2) // 1025 bytes: cut at a character
	brokenKey := sampleItem()
	brokenKey.Key = "a\xffb"
	delivered := delivery.ReportItem{Seq: row.Seq, Attempts: 2, Status: delivery.Status2xx}
	tests := []struct {
		name    string
		row     *delivery.Item
		item    delivery.ReportItem
		action  string
		outcome audit.Outcome
		want    map[string]string // details beyond the endpoint's, and those missing as ""
	}{
		{
			"delivered", &row, delivered, delivery.ActionNotificationDelivered, audit.Succeeded,
			map[string]string{
				"event_id": row.ID(), "event": "put", "bucket": "photos", "key": "2026/a+b.jpg", "version": row.Version.String(),
				"target": "hook", "attempts": "2", "status": "2xx", "node": "node-1", "class": "", "row": "",
			},
		},
		{
			"refused", &row,
			delivery.ReportItem{Seq: row.Seq, Attempts: 1, Class: delivery.ClassRejected, Status: delivery.Status4xx},
			delivery.ActionNotificationRefused, audit.Failed,
			map[string]string{"class": "rejected", "status": "4xx", "attempts": "1"},
		},
		{
			"passed unsent", &row,
			delivery.ReportItem{Seq: row.Seq, Class: delivery.ClassSSEC},
			delivery.ActionNotificationRefused, audit.Failed,
			map[string]string{"class": "sse_c", "status": "", "attempts": "0"},
		},
		{
			"failed", &row,
			delivery.ReportItem{Seq: row.Seq, Attempts: 9, Class: delivery.ClassAuth, Status: delivery.Status4xx},
			delivery.ActionNotificationFailed, audit.Failed,
			map[string]string{"class": "auth"},
		},
		{
			"a NATS acknowledgement", &row,
			delivery.ReportItem{Seq: row.Seq, Attempts: 1, Status: delivery.StatusAck},
			delivery.ActionNotificationDelivered, audit.Succeeded,
			map[string]string{"status": "ack"},
		},
		{
			"a row that is gone", nil, delivered, delivery.ActionNotificationDelivered, audit.Succeeded,
			map[string]string{"row": "dropped", "event_id": row.ID(), "bucket": "", "key": "", "event": "", "version": ""},
		},
		{"a null version", &nullRow, delivered, delivery.ActionNotificationDelivered, audit.Succeeded, map[string]string{"version": "null"}},
		{"no version", &noVersion, delivered, delivery.ActionNotificationDelivered, audit.Succeeded, map[string]string{"version": ""}},
		{"the longest key", &longKey, delivered, delivery.ActionNotificationDelivered, audit.Succeeded, map[string]string{"key": longKey.Key}},
		{"a key that is not UTF-8", &brokenKey, delivered, delivery.ActionNotificationDelivered, audit.Succeeded, map[string]string{"key": "a\uFFFDb"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			record := delivery.NotificationRecord(webhook(), tt.row, tt.item, "node-1", at)
			if record.Action != tt.action || record.Outcome != tt.outcome || record.Actor != "system" ||
				record.Resource != "arn:cactusfs:admin:::target/hook" || !record.Time.Equal(at) || record.Time.Location() != time.UTC {
				t.Fatalf("record = %+v", record)
			}
			if err := record.Validate(); err != nil {
				t.Fatalf("the record is refused by the audit trail: %v", err)
			}
			for key, value := range delivery.EndpointDetails(webhook()) {
				if record.Details[key] != value {
					t.Errorf("detail %s = %q, want %q", key, record.Details[key], value)
				}
			}
			for key, want := range tt.want {
				got, ok := record.Details[key]
				if got != want || ok != (want != "") {
					t.Errorf("detail %s = %q (present %v), want %q", key, got, ok, want)
				}
			}
		})
	}
	record := delivery.NotificationRecord(webhook(), &longerKey, delivered, "node-1", at)
	key := record.Details["key"]
	if err := record.Validate(); err != nil || len(key) > audit.MaxFieldLength || !utf8.ValidString(key) || !strings.HasPrefix(key, "aé") ||
		!strings.Contains(key, "...sha256:") {
		t.Errorf("a key past the bound: %v, %d bytes, %q", err, len(key), key)
	}
	other := longerKey
	other.Key = longerKey.Key[:len(longerKey.Key)-2] + "è"
	if delivery.NotificationRecord(webhook(), &other, delivered, "node-1", at).Details["key"] == key {
		t.Error("two keys that differ past the bound are recorded alike")
	}
	// The records chain like any other.
	first := record.Seal(audit.Record{})
	if err := audit.Verify(audit.Record{}, []audit.Record{first, delivery.NotificationRecord(webhook(), nil, delivered, "n", at).Seal(first)}); err != nil {
		t.Errorf("Verify = %v", err)
	}
}

// sampler is SplitMix64: numbers that are the same on every run, for a
// sample of tests (gosec G404 refuses math/rand). It is no source of secrets.
type sampler struct{ state uint64 }

// Uint64 returns the next number.
func (s *sampler) Uint64() uint64 {
	s.state += 0x9E3779B97F4A7C15
	z := s.state
	z = (z ^ z>>30) * 0xBF58476D1CE4E5B9
	z = (z ^ z>>27) * 0x94D049BB133111EB
	return z ^ z>>31
}

// IntN returns a number in [0, n), for n of at most 65536.
func (s *sampler) IntN(n int) int {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], s.Uint64())
	return int(binary.BigEndian.Uint16(b[:2])) % n
}

// randomMark returns a mark of random bytes written as hexadecimal, which no
// record holds by chance.
func randomMark(r *sampler, label string) string {
	var b [16]byte
	binary.BigEndian.PutUint64(b[:8], r.Uint64())
	binary.BigEndian.PutUint64(b[8:], r.Uint64())
	return label + hex.EncodeToString(b[:])
}

// randomSealed returns a sealed field of random bytes, each part with a mark
// of its own.
func randomSealed(r *sampler, label string) (iam.SealedSecret, []string) {
	marks := []string{randomMark(r, label+"-kms-"), randomMark(r, label+"-wrapped-"), randomMark(r, label+"-nonce-"), randomMark(r, label+"-ct-")}
	return iam.SealedSecret{KMSKeyID: marks[0], WrappedKey: []byte(marks[1]), Nonce: []byte(marks[2]), Ciphertext: []byte(marks[3])}, marks
}

// TestNotificationRecordsHoldNoSecretOfTheTarget is a property: whatever a target
// holds, no record of a notification holds its path - sealed or written into
// its endpoint by somebody who did not validate it - its secret, its signing
// key, its subject or its user, in any field or in its JSON.
func TestNotificationRecordsHoldNoSecretOfTheTarget(t *testing.T) {
	t.Parallel()
	r := &sampler{state: 20261224}
	kinds := []delivery.Kind{delivery.KindWebhook, delivery.KindNATS, delivery.KindS3, "kafka"}
	classes := []delivery.Class{delivery.ClassNone, delivery.ClassRejected, delivery.ClassSSEC, delivery.ClassAuth, delivery.ClassTimeout, "x_y"}
	statuses := []string{"", delivery.StatusAck, delivery.Status2xx, delivery.Status4xx, delivery.Status5xx}
	for range 500 {
		path, secret, signKey := randomMark(r, "path-"), randomMark(r, "secret-"), randomMark(r, "signkey-")
		sealedPath, pathMarks := randomSealed(r, "sealedpath")
		sealedSecret, secretMarks := randomSealed(r, "sealedsecret")
		sealedSign, signMarks := randomSealed(r, "sealedsign")
		subject, user := randomMark(r, "subject-"), randomMark(r, "user-")
		kind := kinds[r.IntN(len(kinds))]
		endpoints := []string{
			"https://host-" + strconv.Itoa(r.IntN(256)) + ".example/" + path,
			"tls://nats.example:4222/" + path + "?token=" + secret,
			path + "@" + secret,
			"https://" + strings.Repeat("h", r.IntN(3000)) + "/" + path,
		}
		target := delivery.Target{
			Name: "t" + strconv.Itoa(r.IntN(256)), Kind: kind, Endpoint: endpoints[r.IntN(len(endpoints))],
			SealedPath: sealedPath, Subject: subject, Auth: delivery.Auth{Mode: delivery.AuthBasic, ID: user},
			Secret: sealedSecret, SignKey: sealedSign, Buckets: []string{"*"},
		}
		row := sampleItem()
		row.Key = randomMark(r, "key-")
		var rowArg *delivery.Item
		if r.IntN(4) > 0 {
			rowArg = &row
		}
		item := delivery.ReportItem{
			Seq: delivery.Seq{Index: r.Uint64() | 1}, Attempts: r.IntN(100), Class: classes[r.IntN(len(classes))],
			Status: statuses[r.IntN(len(statuses))],
		}
		record := delivery.NotificationRecord(target, rowArg, item, "node-1", time.Unix(int64(r.IntN(65536))*int64(r.IntN(65536)), 0))
		if err := record.Validate(); err != nil {
			t.Fatalf("a record the audit trail refuses: %v", err)
		}
		encoded, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		texts := []string{string(encoded), record.Actor, record.Action, record.Resource, record.AccessKeyID, record.SourceIP, record.RequestID}
		for key, value := range record.Details {
			texts = append(texts, key, value)
		}
		forbidden := append([]string{path, secret, signKey, subject, user}, pathMarks...)
		forbidden = append(append(forbidden, secretMarks...), signMarks...)
		for _, text := range texts {
			for _, mark := range forbidden {
				if strings.Contains(text, mark) {
					t.Fatalf("a record holds %q: %q", mark, text)
				}
			}
		}
		if rowArg != nil && record.Details["key"] != row.Key {
			t.Fatalf("the key of the row is not recorded: %q", record.Details["key"])
		}
	}
}

// FuzzAckReport checks Validate against the rule stated again, and that every
// record a valid report makes is one the audit trail takes.
func FuzzAckReport(f *testing.F) {
	f.Add("node-1", "each", []byte{0, 0, 0, 1, 0, 0, 1, 0, 2, 0, 0, 0, 2, 0, 0, 1, 1, 1})
	f.Add("n", "failures", []byte{})
	f.Add("", "each", []byte{0, 0, 0, 1, 0, 0, 1, 0, 0, 0, 0, 1, 0, 0, 1, 0})
	f.Add("node-1", "each", []byte{0, 0, 0, 0, 0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, node, mode string, data []byte) {
		classes := []delivery.Class{delivery.ClassNone, delivery.ClassRejected, delivery.ClassSSEC, delivery.ClassAuth, "newer_one", "Bad", "a b", delivery.Class(strings.Repeat("z", 33))}
		statuses := []string{"", "ack", "2xx", "4xx", "5xx", "3xx", "404", "ACK"}
		report := delivery.AckReport{Node: node, Mode: mode}
		for len(data) >= 9 {
			report.Items = append(report.Items, delivery.ReportItem{
				Seq:      delivery.Seq{Index: uint64(binary.BigEndian.Uint32(data[:4])), Row: binary.BigEndian.Uint16(data[4:6])},
				Attempts: int(data[6]) - 128,
				Class:    classes[int(data[7])%len(classes)],
				Status:   statuses[int(data[8])%len(statuses)],
			})
			data = data[9:]
		}
		want := len(node) >= 1 && len(node) <= 63 && (mode == "each" || mode == "failures") && len(report.Items) <= delivery.MaxAckResults
		for i := 0; want && i < len(node); i++ {
			c := node[i]
			want = (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || (c == '-' && i > 0 && i < len(node)-1)
		}
		for i, item := range report.Items {
			shaped := len(item.Class) <= 32 && strings.Trim(string(item.Class), "abcdefghijklmnopqrstuvwxyz_") == ""
			known := item.Status == "" || item.Status == "ack" || item.Status == "2xx" || item.Status == "4xx" || item.Status == "5xx"
			ordered := item.Seq != (delivery.Seq{}) && (i == 0 || item.Seq.Compare(report.Items[i-1].Seq) > 0)
			want = want && shaped && known && ordered && item.Attempts >= 0
		}
		err := report.Validate()
		if (err == nil) != want {
			t.Fatalf("Validate(%+v) = %v, valid wanted: %v", report, err, want)
		}
		if err != nil {
			return
		}
		row := sampleItem()
		for _, item := range report.Items {
			for _, r := range []*delivery.Item{&row, nil} {
				record := delivery.NotificationRecord(webhook(), r, item, report.Node, time.Unix(0, 0))
				if err := record.Validate(); err != nil || len(record.Details) > audit.MaxDetails {
					t.Fatalf("a record of a valid report is refused: %v", err)
				}
			}
		}
	})
}
