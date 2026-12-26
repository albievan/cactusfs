package adminapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/albievan/cactusfs/internal/domain"
)

// requiredFields are, for each operation as the router matches it whose
// JSON body the contract gives required fields, those fields - at the top
// of the body, as the contract lists them in `required` (a test holds the
// two together). The generated decoder does not enforce them: a field that
// is not there is decoded as its zero value, and a body of
// {"password": "..."} to PUT /users/{name} would take the user's groups and
// roles away and enable a disabled user. A body without one of them is
// refused before the operation is carried out.
func requiredFields() map[string][]string {
	return map[string][]string{
		"POST " + BasePath + "/session":                       {"username", "password"},
		"POST " + BasePath + "/session/unlock":                {"password"},
		"PUT " + BasePath + "/mail/settings":                  {"host", "port", "tls", "from", "console_url"},
		"PUT " + BasePath + "/settings/sub-buckets":           {"max_depth"},
		"PUT " + BasePath + "/settings/uploads":               {"default_max_upload_bytes"},
		"PUT " + BasePath + "/settings/sharing":               {"enabled", "link_ttl_minutes", "max_object_bytes", "max_shares_per_day", "record_retention_days"},
		"POST " + BasePath + "/email-shares/codes":            {"bucket", "key"},
		patternSendEmailShare:                                 {"request_id", "destination_email", "password", "code"},
		patternReceiveInspect:                                 {"token"},
		patternReceiveClaim:                                   {"token", "otp"},
		"POST " + BasePath + "/mail/settings/test":            {"to"},
		"POST " + BasePath + "/password-reset":                {"login"},
		"POST " + BasePath + "/password-reset/confirm":        {"token", "password"},
		"POST " + BasePath + "/buckets":                       {"name"},
		"PUT " + BasePath + "/buckets/{bucket}/quota":         {"quota_bytes"},
		"PUT " + BasePath + "/buckets/{bucket}/policy":        {"document"},
		"PUT " + BasePath + "/buckets/{bucket}/tags":          {"tags"},
		"PUT " + BasePath + "/buckets/{bucket}/tag-rules":     {"lowercase", "catalogue_only", "required"},
		"PUT " + BasePath + "/buckets/{bucket}/object/tags":   {"tags"},
		"PUT " + BasePath + "/buckets/{bucket}/notifications": {"rules"},
		"PUT " + BasePath + "/buckets/{bucket}/lifecycle":     {"rules"},
		"PUT " + BasePath + "/buckets/{bucket}/replication":   {"target", "destination_bucket", "rules"},
		"PUT " + BasePath + "/buckets/{bucket}/replica":       {"source"},
		"POST " + BasePath + "/users":                         {"name"},
		"PUT " + BasePath + "/users/{name}":                   {"groups", "roles", "disabled"},
		"POST " + BasePath + "/groups":                        {"name", "roles"},
		"PUT " + BasePath + "/groups/{name}":                  {"roles"},
		"POST " + BasePath + "/roles":                         {"name", "policies"},
		"PUT " + BasePath + "/roles/{name}":                   {"policies"},
		"POST " + BasePath + "/policies":                      {"name", "document"},
		"PUT " + BasePath + "/policies/{name}":                {"document"},
		"POST " + BasePath + "/upgrade":                       {"version", "password"},
		"PUT " + BasePath + "/targets/{name}":                 {"kind", "buckets"},
		"POST " + BasePath + "/tag-definitions":               {"key"},
		"PUT " + BasePath + "/tag-definitions/{key}":          {"description", "values"},
		patternValidatePolicy:                                 {"document"},
		patternValidateBucketPolicy:                           {"document"},
		patternValidateSubBucketPolicy:                        {"policy"},

		// Name transformations (PLAN AJ.9).
		"PUT " + BasePath + "/buckets/{bucket}/transformations": {"rules"},
		patternTestTransformations:                              {"name"},

		// Name transformations of every version (PLAN AS.8).
		"PUT " + BasePath + "/buckets/{bucket}/transformation-rules": {"rules"},
		patternTestTransformationRules:                               {"name"},

		// Counts under prefixes (PLAN BC.2).
		patternCountUnderPrefixes: {"prefixes"},

		// Backups and restores (ADR-0058).
		"PUT " + BasePath + "/backup/destinations/{name}":          {"kind", "purpose"},
		"POST " + BasePath + "/backup/destinations/{name}/connect": {"recovery_key"},
		"DELETE " + BasePath + "/backups/{id}":                     {"password"},
		"POST " + BasePath + "/backups/{id}/verify":                {"mode"},
		"POST " + BasePath + "/restores":                           {"kind"},

		// Throttling (ADR-0059).
		patternPutThrottleSettings: {"revision", "enabled", "mode", "defaults", "queue", "entries"},
	}
}

// patternPutThrottleSettings is the route of putThrottleSettings.
const patternPutThrottleSettings = "PUT " + BasePath + "/settings/throttling"

// requiredObjectFields are, for each operation as the router matches it, for
// an object at the top of its body, the fields the contract requires of it
// - and, for a field that is itself an object, of that, dotted. The
// throttling settings are held to it (ADR-0059): a default without
// "rate_milli" would be decoded as a rate of 0, no limit at all, and a queue
// without "enabled" as a queue that is off, and nobody would have said so.
// An operation listed here is listed in requiredFields too, with the
// objects.
func requiredObjectFields() map[string]map[string][]string {
	limit := []string{"rate_milli"}
	return map[string]map[string][]string{
		patternPutThrottleSettings: {
			"defaults":            {"user", "access_key", "address", "bucket"},
			"defaults.user":       limit,
			"defaults.access_key": limit,
			"defaults.address":    limit,
			"defaults.bucket":     limit,
			"queue":               {"enabled", "max_wait_ms", "depth", "node_capacity"},
		},
	}
}

// requiredItemFields are, for each operation as the router matches it, for
// an array at the top of its body, the fields the contract requires of each
// item. The generated types keep them as plain values (a bool, an int), so
// that an item that leaves one out is decoded as its zero value: a rule of
// a replication configuration without "enabled" would be a rule that is
// off, one without "delete_markers" a rule that copies none, and nobody
// would have said so. An operation listed here is listed in requiredFields
// too, with the array.
//
// The replication configuration is held to it (PLAN 8.1.3 review), and so
// are lifecycle rules (PLAN AJ.1), whose "enabled" left out would be a rule
// that is off without anybody having said so, and the rules of name
// transformations (PLAN AJ.9), for the same reason and because a rule
// without a pattern or a target is no rule.
// The rules of notifications are not: their contract also requires "id",
// and the use case gives one to a rule without (PLAN 8.2.2); holding them
// to it would change what those requests are answered.
func requiredItemFields() map[string]map[string][]string {
	return map[string]map[string][]string{
		"PUT " + BasePath + "/buckets/{bucket}/replication": {"rules": {"id", "enabled", "priority", "delete_markers"}},
		"PUT " + BasePath + "/buckets/{bucket}/lifecycle":   {"rules": {"enabled"}},

		"PUT " + BasePath + "/buckets/{bucket}/transformations": {"rules": {"enabled", "pattern", "target_bucket"}},
		// A rule without a scope would be about every key, and nobody would
		// have said so (PLAN AS.8).
		"PUT " + BasePath + "/buckets/{bucket}/transformation-rules": {"rules": {"enabled", "scope", "target"}},
		// An entry without a rate would be one without a limit (ADR-0059).
		patternPutThrottleSettings: {"entries": {"scope", "key", "rate_milli"}},
	}
}

// policyFields are, for each operation as the router matches it whose JSON
// body carries a policy document, the field that holds it. The document
// reaches the parser as it was sent (api.PolicyDocument is a
// json.RawMessage), and the parser refuses a key given twice inside it; the
// generated decoder, though, matches the body's own keys without regard to
// case and keeps the last of two, so a body that gives the field twice -
// "document" and "Document" - would be judged by one document while a
// reader of the request saw the other. Such a body is refused. The
// validations of a policy (ADR-0032) are held to it as their puts are, so
// that what is validated is what would be put.
func policyFields() map[string]string {
	return map[string]string{
		"PUT " + BasePath + "/buckets/{bucket}/policy":            "document",
		"PUT " + BasePath + "/buckets/{bucket}/subbuckets/{name}": "policy",
		"POST " + BasePath + "/policies":                          "document",
		"PUT " + BasePath + "/policies/{name}":                    "document",
		"POST " + BasePath + "/users/{name}/keys":                 "inline_policy",
		patternValidatePolicy:                                     "document",
		patternValidateBucketPolicy:                               "document",
		patternValidateSubBucketPolicy:                            "policy",
	}
}

// refuseRepeatedPolicy refuses a body of an operation of policyFields that
// gives its policy field more than once, in any case. A body that is not a
// JSON object is left to the decoder, which refuses it. Nothing of the body
// is in the error.
func refuseRepeatedPolicy(pattern string, body []byte) error {
	field, ok := policyFields()[pattern]
	if !ok {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil
	}
	seen := false
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil
		}
		if key, _ := token.(string); strings.EqualFold(key, field) {
			if seen {
				return fmt.Errorf("%w: the body gives %q more than once", domain.ErrInvalidArgument, field)
			}
			seen = true
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil
		}
	}
	return nil
}

// missingField returns the first of fields that body does not give a value:
// a field that is not there, or is null. A key that is the field written in
// another case and is null counts as well: the generated decoder matches
// names without regard to case, and would decode that null over the value.
// The error wraps domain.ErrInvalidArgument for a body that is not a JSON
// object. Nothing of the body is in the error.
func missingField(body []byte, fields []string) (string, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(body, &object); err != nil || object == nil {
		return "", fmt.Errorf("%w: the body must be a JSON object", domain.ErrInvalidArgument)
	}
	null := func(value json.RawMessage) bool { return bytes.Equal(bytes.TrimSpace(value), []byte("null")) }
	for _, field := range fields {
		value, ok := object[field]
		if !ok || null(value) {
			return field, nil
		}
		for key, value := range object {
			if key != field && strings.EqualFold(key, field) && null(value) {
				return field, nil
			}
		}
	}
	return "", nil
}

// requireFields refuses a body that lacks a field the contract requires of
// the operation. It returns nil for an operation without such fields.
func requireFields(pattern string, body []byte) error {
	fields := requiredFields()[pattern]
	if len(fields) == 0 {
		return nil
	}
	missing, err := missingField(body, fields)
	if err != nil {
		return err
	}
	if missing != "" {
		return fmt.Errorf("%w: the body must give %q a value", domain.ErrInvalidArgument, missing)
	}
	if err := requireItemFields(pattern, body); err != nil {
		return err
	}
	return requireObjectFields(pattern, body)
}

// requireObjectFields refuses a body an object of which lacks a field the
// contract requires of it (requiredObjectFields). An object given under its
// name in another case is held to it too: the generated decoder would read
// it. A value that is not an object is left to the decoder, which refuses
// it. Nothing of the body is in the error.
func requireObjectFields(pattern string, body []byte) error {
	objects := requiredObjectFields()[pattern]
	for path, fields := range objects {
		values := []json.RawMessage{body}
		for _, step := range strings.Split(path, ".") {
			var next []json.RawMessage
			for _, value := range values {
				var object map[string]json.RawMessage
				if json.Unmarshal(value, &object) != nil {
					continue
				}
				for key, inner := range object {
					if strings.EqualFold(key, step) {
						next = append(next, inner)
					}
				}
			}
			values = next
		}
		for _, value := range values {
			missing, err := missingField(value, fields)
			if err != nil {
				continue
			}
			if missing != "" {
				return fmt.Errorf("%w: %q must give %q a value", domain.ErrInvalidArgument, path, missing)
			}
		}
	}
	return nil
}

// requireItemFields refuses a body an item of whose arrays lacks a field the
// contract requires of it (requiredItemFields), or is not a JSON object. An
// array given under its name in another case is held to it too: the
// generated decoder would read it. A value that is not an array is left to
// the decoder, which refuses it. Nothing of the body is in the error.
func requireItemFields(pattern string, body []byte) error {
	arrays := requiredItemFields()[pattern]
	if len(arrays) == 0 {
		return nil
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(body, &object); err != nil {
		return fmt.Errorf("%w: the body must be a JSON object", domain.ErrInvalidArgument)
	}
	for field, fields := range arrays {
		for key, value := range object {
			if !strings.EqualFold(key, field) {
				continue
			}
			var items []json.RawMessage
			if json.Unmarshal(value, &items) != nil {
				continue
			}
			for _, item := range items {
				missing, err := missingField(item, fields)
				if err != nil {
					return fmt.Errorf("%w: each of %q must be a JSON object", domain.ErrInvalidArgument, field)
				}
				if missing != "" {
					return fmt.Errorf("%w: each of %q must give %q a value", domain.ErrInvalidArgument, field, missing)
				}
			}
		}
	}
	return nil
}
