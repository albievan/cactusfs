package throttle

import "testing"

func TestExempt(t *testing.T) {
	tests := []struct {
		api       API
		operation string
		want      bool
	}{
		{APIAdmin, "signIn", true},
		{APIAdmin, "getSession", true},
		{APIAdmin, "signOut", true},
		{APIAdmin, "unlockSession", true},
		{APIAdmin, "getOpenAPIJSON", true},
		{APIAdmin, "getOpenAPIYAML", true},
		{APIAdmin, "getThrottleSettings", true},
		{APIAdmin, "putThrottleSettings", true},
		{APIAdmin, "explainThrottle", true},
		{APIAdmin, "getThrottleStatus", true},
		{APIAdmin, "listBuckets", false},
		{APIAdmin, "putObject", false},
		{APIAdmin, "requestPasswordReset", false},
		{APIAdmin, "SignIn", false},
		{APIAdmin, "", false},
		{APIS3, "GetObject", false},
		{APIS3, "signIn", false},
		{API("other"), "signIn", false},
	}
	for _, tt := range tests {
		if got := Exempt(tt.api, tt.operation); got != tt.want {
			t.Errorf("Exempt(%q, %q) = %v, want %v", tt.api, tt.operation, got, tt.want)
		}
	}
}

// TestExemptOperationsAreTheTable: the list and the switch agree.
func TestExemptOperationsAreTheTable(t *testing.T) {
	ops := ExemptOperations(APIAdmin)
	if len(ops) != 10 {
		t.Errorf("ExemptOperations(admin) has %d operations, want 10", len(ops))
	}
	for _, op := range ops {
		if !Exempt(APIAdmin, op) {
			t.Errorf("%q is listed but not exempt", op)
		}
	}
	ops[0] = "changed"
	if ExemptOperations(APIAdmin)[0] == "changed" {
		t.Error("ExemptOperations shares its slice")
	}
	if got := ExemptOperations(APIS3); got != nil {
		t.Errorf("ExemptOperations(s3) = %v, want none", got)
	}
	exempt := true
	if n := testing.AllocsPerRun(100, func() { exempt = Exempt(APIAdmin, "putObject") }); n != 0 || exempt {
		t.Errorf("Exempt allocates %v times, answers %v", n, exempt)
	}
}
