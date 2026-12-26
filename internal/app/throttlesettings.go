package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/audit"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/throttle"
	"github.com/albievan/cactusfs/internal/ports"
)

// throttleResource is what the throttling settings and status are asked on.
func throttleResource() iam.Resource { return iam.Resource{Admin: "throttling"} }

// ThrottleDirectory is what the settings service asks whether the key of an
// entry names something that is there (ADR-0059 item 34, question 182).
type ThrottleDirectory struct {
	// Users finds users and access keys.
	Users interface {
		GetUser(ctx context.Context, name string) (iam.User, error)
		ResolveIdentity(ctx context.Context, accessKeyID string) (iam.Identity, error)
	}
	// Root finds root's access key.
	Root ports.RootCredentialStore
	// Buckets finds buckets.
	Buckets interface {
		GetBucket(ctx context.Context, name string) (bucket.Bucket, error)
	}
	// SubBuckets finds sub-buckets.
	SubBuckets ports.SubBucketGetter
}

// ThrottleSettingsConfig is what a ThrottleSettingsService is made of.
type ThrottleSettingsConfig struct {
	Store ports.ThrottleSettingsStore
	Authz ports.Authorizer
	// Auditor builds the records of changes; without one every change is
	// refused.
	Auditor   *Auditor
	Directory ThrottleDirectory
	// Cluster says how many gateways divide a limit, for Explain; nil is
	// one.
	Cluster ports.ClusterView
}

// ThrottleSettingsService reads, changes and explains the deployment's
// request throttling settings (ADR-0059): one document of limits per user,
// access key, address, bucket and sub-bucket, and the queues. Every call
// passes the single authorizer first, on the administrative resource
// "throttling"; a change names the revision it was based on and carries its
// audit record into the Raft entry that makes it.
type ThrottleSettingsService struct {
	cfg ThrottleSettingsConfig
}

// NewThrottleSettingsService returns a ThrottleSettingsService.
func NewThrottleSettingsService(cfg ThrottleSettingsConfig) *ThrottleSettingsService {
	return &ThrottleSettingsService{cfg: cfg}
}

// ThrottleSettingsView is the document and, by the index of each entry,
// whether its key names something that is there now.
type ThrottleSettingsView struct {
	Settings throttle.Settings
	Exists   []bool
}

// Get returns the document - the built-in one, which enforces nothing,
// while none was stored - and whether each entry's key is there. The caller
// must hold admin:GetThrottleSettings.
func (s *ThrottleSettingsService) Get(ctx context.Context, p iam.Principal) (ThrottleSettingsView, error) {
	if err := s.cfg.Authz.Authorize(ctx, iam.Request{Principal: p, Action: iam.ActionGetThrottleSettings, Resource: throttleResource()}); err != nil {
		return ThrottleSettingsView{}, fmt.Errorf("throttlesettings.Get: %w", err)
	}
	settings, err := s.cfg.Store.GetThrottleSettings(ctx)
	if err != nil {
		return ThrottleSettingsView{}, fmt.Errorf("throttlesettings.Get: %w", err)
	}
	view := ThrottleSettingsView{Settings: settings, Exists: make([]bool, len(settings.Entries))}
	for i, e := range settings.Entries {
		if view.Exists[i], err = s.exists(ctx, e); err != nil {
			return ThrottleSettingsView{}, fmt.Errorf("throttlesettings.Get: %w", err)
		}
	}
	return view, nil
}

// Put replaces the document when settings.Revision is the revision stored,
// and returns what was stored, at the next revision. The caller must hold
// admin:PutThrottleSettings, asked before the document is looked at. A
// document that does not validate, or an entry new or changed since the
// stored document whose key names nothing that is there, wraps
// domain.ErrInvalidArgument, naming the entry by its index; a revision that
// moved wraps domain.ErrConflict; below metadata level 20 the error is a
// *ports.BelowLevelError. Nothing is changed then. Entries kept as they
// were are not checked again: one whose user or bucket was deleted since
// stays, shown as not there. The change is audited in the entry that
// makes it, with a bounded account of what changed.
func (s *ThrottleSettingsService) Put(ctx context.Context, p iam.Principal, settings throttle.Settings) (ThrottleSettingsView, error) {
	if err := s.cfg.Authz.Authorize(ctx, iam.Request{Principal: p, Action: iam.ActionPutThrottleSettings, Resource: throttleResource()}); err != nil {
		return ThrottleSettingsView{}, fmt.Errorf("throttlesettings.Put: %w", err)
	}
	if settings.Entries == nil {
		settings.Entries = []throttle.Entry{}
	}
	if err := settings.Validate(); err != nil {
		return ThrottleSettingsView{}, fmt.Errorf("throttlesettings.Put: %w", err)
	}
	if s.cfg.Auditor == nil {
		return ThrottleSettingsView{}, fmt.Errorf("throttlesettings.Put: %w: no audit trail to record the change in", domain.ErrUnavailable)
	}
	stored, err := s.cfg.Store.GetThrottleSettings(ctx)
	if err != nil {
		return ThrottleSettingsView{}, fmt.Errorf("throttlesettings.Put: %w", err)
	}
	if stored.Revision != settings.Revision {
		return ThrottleSettingsView{}, fmt.Errorf("throttlesettings.Put: %w: the throttling settings are at revision %d, not %d", domain.ErrConflict, stored.Revision, settings.Revision)
	}
	before := map[limiterKey]throttle.Limit{}
	for _, e := range stored.Entries {
		before[limiterKey{scope: e.Scope, key: e.Key}] = e.Limit
	}
	exists := make([]bool, len(settings.Entries))
	for i, e := range settings.Entries {
		was, kept := before[limiterKey{scope: e.Scope, key: e.Key}]
		if kept && was == e.Limit {
			if exists[i], err = s.exists(ctx, e); err != nil {
				return ThrottleSettingsView{}, fmt.Errorf("throttlesettings.Put: %w", err)
			}
			continue
		}
		there, err := s.exists(ctx, e)
		if err != nil {
			return ThrottleSettingsView{}, fmt.Errorf("throttlesettings.Put: %w", err)
		}
		if !there {
			return ThrottleSettingsView{}, fmt.Errorf("throttlesettings.Put: %w: entry %d: its %s is not there", throttle.ErrInvalidSettings, i, scopeWords(e.Scope))
		}
		exists[i] = true
	}
	record := s.cfg.Auditor.Record(p, iam.ActionPutThrottleSettings, throttleResource(), audit.Succeeded, throttleDiff(stored, settings))
	saved, err := s.cfg.Store.PutThrottleSettings(ctx, settings, record)
	if err != nil {
		return ThrottleSettingsView{}, fmt.Errorf("throttlesettings.Put: %w", err)
	}
	return ThrottleSettingsView{Settings: saved, Exists: exists}, nil
}

// scopeWords names what a scope's key names, for an error.
func scopeWords(s throttle.Scope) string {
	switch s {
	case throttle.ScopeUser:
		return "user"
	case throttle.ScopeAccessKey:
		return "access key"
	case throttle.ScopeBucket:
		return "bucket"
	case throttle.ScopeSubBucket:
		return "sub-bucket"
	}
	return "key"
}

// exists reports whether an entry's key names something that is there: an
// address always does, as do root and the anonymous user.
func (s *ThrottleSettingsService) exists(ctx context.Context, e throttle.Entry) (bool, error) {
	d := s.cfg.Directory
	notThere := func(err error, sentinels ...error) (bool, error) {
		if err == nil {
			return true, nil
		}
		for _, sentinel := range sentinels {
			if errors.Is(err, sentinel) {
				return false, nil
			}
		}
		return false, err
	}
	switch e.Scope {
	case throttle.ScopeUser:
		if e.Key == throttle.RootKey || e.Key == throttle.AnonymousKey {
			return true, nil
		}
		if d.Users == nil {
			return false, nil
		}
		_, err := d.Users.GetUser(ctx, e.Key)
		return notThere(err, domain.ErrEntityNotFound)
	case throttle.ScopeAccessKey:
		if d.Root != nil {
			root, err := d.Root.GetRootCredential(ctx)
			if err == nil && root.AccessKeyID == e.Key {
				return true, nil
			}
		}
		if d.Users == nil {
			return false, nil
		}
		_, err := d.Users.ResolveIdentity(ctx, e.Key)
		return notThere(err, domain.ErrCredentialNotFound, domain.ErrEntityNotFound)
	case throttle.ScopeBucket:
		if d.Buckets == nil {
			return false, nil
		}
		_, err := d.Buckets.GetBucket(ctx, e.Key)
		return notThere(err, domain.ErrBucketNotFound)
	case throttle.ScopeSubBucket:
		// A key that is no sub-bucket's names nothing: Validate refuses
		// one before it is stored.
		name, path, parseErr := throttle.ParseSubBucketKey(e.Key)
		if parseErr != nil || d.SubBuckets == nil {
			return false, nil
		}
		_, err := d.SubBuckets.GetSubBucket(ctx, name, path)
		return notThere(err, domain.ErrSubBucketNotFound, domain.ErrBucketNotFound)
	}
	return true, nil
}

// throttleDiff is the bounded account of a change the audit record holds:
// the new revision, the switches, how many entries there are, and the
// entries added, removed and changed, and the defaults changed, by name.
func throttleDiff(before, after throttle.Settings) map[string]string {
	details := map[string]string{
		"revision": strconv.FormatUint(after.Revision+1, 10),
		"enabled":  strconv.FormatBool(after.Enabled),
		"mode":     string(after.Mode),
		"queue":    strconv.FormatBool(after.Queue.Enabled),
		"entries":  strconv.Itoa(len(after.Entries)),
	}
	if before.Queue != after.Queue {
		details["queue_settings"] = fmt.Sprintf("max_wait_ms=%d depth=%d node_capacity=%d", after.Queue.MaxWaitMS, after.Queue.Depth, after.Queue.NodeCapacity)
	}
	var defaults []string
	for _, d := range []struct {
		name          string
		before, after throttle.Limit
	}{
		{"user", before.Defaults.User, after.Defaults.User},
		{"access_key", before.Defaults.AccessKey, after.Defaults.AccessKey},
		{"address", before.Defaults.Address, after.Defaults.Address},
		{"bucket", before.Defaults.Bucket, after.Defaults.Bucket},
	} {
		if d.before != d.after {
			defaults = append(defaults, d.name+"="+d.after.Rate.String())
		}
	}
	if len(defaults) > 0 {
		details["defaults_changed"] = strings.Join(defaults, " ")
	}
	old := map[limiterKey]throttle.Limit{}
	for _, e := range before.Entries {
		old[limiterKey{scope: e.Scope, key: e.Key}] = e.Limit
	}
	var added, changed, removed []string
	seen := map[limiterKey]bool{}
	for _, e := range after.Entries {
		k := limiterKey{scope: e.Scope, key: e.Key}
		seen[k] = true
		was, ok := old[k]
		switch {
		case !ok:
			added = append(added, e.Scope.String()+":"+e.Key+"="+e.Rate.String())
		case was != e.Limit:
			changed = append(changed, e.Scope.String()+":"+e.Key+"="+e.Rate.String())
		}
	}
	for _, e := range before.Entries {
		if !seen[limiterKey{scope: e.Scope, key: e.Key}] {
			removed = append(removed, e.Scope.String()+":"+e.Key)
		}
	}
	for name, list := range map[string][]string{"added": added, "changed": changed, "removed": removed} {
		if len(list) > 0 {
			details[name] = boundedList(list)
		}
	}
	return details
}

// throttleDiffKeys is how many keys each list of the audit record of a
// change names at most; the rest are counted.
const throttleDiffKeys = 20

// boundedList says a list of an audit record: its count, then at most
// throttleDiffKeys of its keys in order and how many more there are - a
// change of 1000 entries makes a record of bounded size.
func boundedList(list []string) string {
	slices.Sort(list)
	shown := list[:min(len(list), throttleDiffKeys)]
	out := strconv.Itoa(len(list)) + ": " + strings.Join(shown, ", ")
	if more := len(list) - len(shown); more > 0 {
		out += " and " + strconv.Itoa(more) + " more"
	}
	return out
}

// ThrottleExplanation is which limits apply to a request, as every gateway
// enforces them now.
type ThrottleExplanation struct {
	Enabled  bool
	Mode     throttle.Mode
	Gateways int
	Revision uint64
	// Limits are the limits that apply, outermost first, and whether the
	// key of the entry that set each is there.
	Limits []ExplainedLimit
}

// ExplainedLimit is one limit that applies to a request.
type ExplainedLimit struct {
	throttle.Applied
	// Exists is whether the key of the entry that set the limit is there;
	// true for a scope's default.
	Exists bool
}

// Explain says which limits apply to a request of the facts given, by the
// stored document and the number of gateways now (ADR-0059). The caller
// must hold admin:GetThrottleSettings. A request no limit applies to has
// no Limits.
func (s *ThrottleSettingsService) Explain(ctx context.Context, p iam.Principal, f throttle.Facts) (ThrottleExplanation, error) {
	if err := s.cfg.Authz.Authorize(ctx, iam.Request{Principal: p, Action: iam.ActionGetThrottleSettings, Resource: throttleResource()}); err != nil {
		return ThrottleExplanation{}, fmt.Errorf("throttlesettings.Explain: %w", err)
	}
	settings, err := s.cfg.Store.GetThrottleSettings(ctx)
	if err != nil {
		return ThrottleExplanation{}, fmt.Errorf("throttlesettings.Explain: %w", err)
	}
	gateways, err := GatewayCount(ctx, s.cfg.Cluster)
	if err != nil {
		// An explanation by a guessed number of gateways would be wrong.
		return ThrottleExplanation{}, fmt.Errorf("throttlesettings.Explain: %w", err)
	}
	compiled, err := throttle.Compile(settings, gateways)
	if err != nil {
		return ThrottleExplanation{}, fmt.Errorf("throttlesettings.Explain: %w", err)
	}
	out := ThrottleExplanation{Enabled: settings.Enabled, Mode: settings.Mode, Gateways: compiled.Gateways(), Revision: settings.Revision, Limits: []ExplainedLimit{}}
	for _, a := range compiled.Resolve(f) {
		limit := ExplainedLimit{Applied: a, Exists: true}
		if a.Entry != "" {
			if limit.Exists, err = s.exists(ctx, throttle.Entry{Scope: a.Scope, Key: a.Entry}); err != nil {
				return ThrottleExplanation{}, fmt.Errorf("throttlesettings.Explain: %w", err)
			}
		}
		out.Limits = append(out.Limits, limit)
	}
	return out, nil
}

// MaxWaitOf returns a limit's max wait in whole milliseconds, for a view.
func MaxWaitOf(e throttle.Effective) int64 { return int64(e.MaxWait / time.Millisecond) }
