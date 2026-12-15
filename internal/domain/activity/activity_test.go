package activity_test

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/albievan/cactusfs/internal/domain/activity"
)

func TestTransition(t *testing.T) {
	t.Parallel()
	all := []activity.State{
		activity.StateQueued, activity.StateRunning, activity.StateCancelling, activity.StateCancelled,
		activity.StateDone, activity.StateFailed, activity.StateInterrupted,
	}
	legal := map[[2]activity.State]bool{
		{activity.StateQueued, activity.StateRunning}:         true,
		{activity.StateQueued, activity.StateCancelled}:       true,
		{activity.StateQueued, activity.StateFailed}:          true,
		{activity.StateQueued, activity.StateInterrupted}:     true,
		{activity.StateRunning, activity.StateCancelling}:     true,
		{activity.StateRunning, activity.StateDone}:           true,
		{activity.StateRunning, activity.StateFailed}:         true,
		{activity.StateRunning, activity.StateInterrupted}:    true,
		{activity.StateCancelling, activity.StateCancelled}:   true,
		{activity.StateCancelling, activity.StateInterrupted}: true,
	}
	for _, from := range all {
		for _, to := range all {
			err := activity.Transition(from, to)
			if legal[[2]activity.State{from, to}] != (err == nil) {
				t.Errorf("Transition(%s, %s) = %v", from, to, err)
			}
			if err != nil && !errors.Is(err, activity.ErrIllegalTransition) {
				t.Errorf("Transition(%s, %s) = %v, not ErrIllegalTransition", from, to, err)
			}
		}
		if from.Final() != (from == activity.StateCancelled || from == activity.StateDone ||
			from == activity.StateFailed || from == activity.StateInterrupted) {
			t.Errorf("%s.Final() = %v", from, from.Final())
		}
	}
}

func TestRefuse(t *testing.T) {
	t.Parallel()
	var a activity.Activity
	a.Refuse("access denied")
	a.Refuse("access denied")
	for i := range activity.MaxRefusalReasons + 3 {
		a.Refuse(fmt.Sprintf("reason %d", i))
	}
	if a.Failed != int64(activity.MaxRefusalReasons+5) {
		t.Errorf("Failed = %d", a.Failed)
	}
	if len(a.Refusals) != activity.MaxRefusalReasons {
		t.Fatalf("%d reasons kept", len(a.Refusals))
	}
	if a.Refusals[0] != (activity.Refusal{Reason: "access denied", Count: 2}) {
		t.Errorf("first = %+v", a.Refusals[0])
	}
	var sum int64
	for _, r := range a.Refusals {
		sum += r.Count
	}
	if sum != a.Failed {
		t.Errorf("reasons count %d of %d", sum, a.Failed)
	}
}

func TestIDsAndNames(t *testing.T) {
	t.Parallel()
	id, err := activity.NewID(bytes.NewReader(bytes.Repeat([]byte{0xab}, 16)))
	if err != nil || id != "abababababababababababababababab" || !activity.ValidID(id) {
		t.Errorf("NewID = %q, %v", id, err)
	}
	if _, err := activity.NewID(bytes.NewReader([]byte{1})); err == nil {
		t.Error("NewID of too little entropy did not fail")
	}
	for _, bad := range []string{"", "abc", "zzababababababababababababababab", "abababababababababababababababab0"} {
		if activity.ValidID(bad) {
			t.Errorf("ValidID(%q)", bad)
		}
	}
	if activity.Resource(id) != "activity/"+id {
		t.Error(activity.Resource(id))
	}
	cases := []struct {
		in   activity.Initiator
		want string
	}{
		{activity.Initiator{User: "alice", Via: activity.ViaConsole}, "user/alice"},
		{activity.Initiator{User: "bob", AccessKeyID: "AK", Via: activity.ViaAPIKey}, "user/bob"},
		{activity.Initiator{AccessKeyID: "ROOT", Via: activity.ViaRoot}, ""},
	}
	for _, c := range cases {
		if got := c.in.Owner(); got != c.want {
			t.Errorf("Owner(%+v) = %q", c.in, got)
		}
	}
}

func TestKinds(t *testing.T) {
	t.Parallel()
	for kind, deletion := range map[activity.Kind]bool{
		activity.KindDeleteKeys: true, activity.KindDeleteAll: true, activity.KindUpload: false, activity.KindScrub: false,
		activity.KindHeal: false, activity.KindLifecycle: false, activity.KindGC: false, activity.KindResync: false,
		activity.KindTransform: false, activity.KindTransformRun: false,
	} {
		if kind.Deletion() != deletion {
			t.Errorf("%s.Deletion() = %v", kind, kind.Deletion())
		}
	}
}
