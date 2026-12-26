package adminapi_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/api/openapi"
	"github.com/albievan/cactusfs/internal/domain/throttle"
)

// TestExemptOperationsAreOperationsOfTheContract (PLAN BR.1, ADR-0059 item
// 23): every operation the domain never throttles is an operationId of
// api/openapi/admin.yaml and answers no 429 Throttled; every other
// operation that needs a caller is throttled, and says so. An operation
// that needs none (security: []) keeps its own throttles.
func TestExemptOperationsAreOperationsOfTheContract(t *testing.T) {
	t.Parallel()
	var doc struct {
		Paths map[string]map[string]struct {
			OperationID string                     `json:"operationId"`
			Security    *[]map[string][]string     `json:"security"`
			Responses   map[string]json.RawMessage `json:"responses"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(openapi.AdminJSON(), &doc); err != nil {
		t.Fatal(err)
	}
	type operation struct {
		public, throttled bool
	}
	ops := map[string]operation{}
	for _, methods := range doc.Paths {
		for _, op := range methods {
			if op.OperationID == "" {
				continue
			}
			// The shared response, or an operation's own 429 that also
			// says it may be Throttled.
			var tooMany struct {
				Ref         string `json:"$ref"`
				Description string `json:"description"`
			}
			_ = json.Unmarshal(op.Responses["429"], &tooMany)
			ops[op.OperationID] = operation{
				public: op.Security != nil && len(*op.Security) == 0,
				throttled: tooMany.Ref == "#/components/responses/Throttled" ||
					strings.Contains(tooMany.Description, "(`code` is `Throttled`"),
			}
		}
	}
	for _, name := range throttle.ExemptOperations(throttle.APIAdmin) {
		if _, ok := ops[name]; !ok {
			t.Errorf("the exempt operation %s is not an operation of the contract", name)
		}
	}
	for id, op := range ops {
		exempt := throttle.Exempt(throttle.APIAdmin, id)
		switch {
		case exempt && op.throttled:
			t.Errorf("%s is never throttled but answers 429 Throttled", id)
		case !exempt && !op.public && !op.throttled:
			t.Errorf("%s needs a caller and is throttled, but the contract has no 429 Throttled", id)
		}
	}
}
