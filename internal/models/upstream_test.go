package models

import (
	"encoding/json"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func validUpstreamIn() UpstreamIn {
	input := DefaultUpstreamIn()
	input.Name = "primary"
	input.BaseURL = "https://api.example.com"
	return input
}

// The proxy looks a request's effort up in lower case, so a table written with
// any other casing has to be normalized on the way in or it never matches.
func TestValidateNormalizesEffortMappingKeys(t *testing.T) {
	input := validUpstreamIn()
	input.EffortMappings = map[string]string{"  MAX  ": "  xhigh  "}

	if err := input.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if got := input.EffortMappings["max"]; got != "xhigh" {
		t.Errorf("effort mappings = %v, want max mapped to xhigh", input.EffortMappings)
	}
}

// The console posts the whole table on every save, so a row the operator has
// only half typed must not refuse the rest of the form.
func TestValidateDropsHalfWrittenEffortMappings(t *testing.T) {
	input := validUpstreamIn()
	input.EffortMappings = map[string]string{"max": "xhigh", "high": "", "": "low"}

	if err := input.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if len(input.EffortMappings) != 1 || input.EffortMappings["max"] != "xhigh" {
		t.Errorf("effort mappings = %v, want only the complete entry", input.EffortMappings)
	}
}

func TestValidateRejectsUnusableEffortMappings(t *testing.T) {
	tooMany := map[string]string{}
	for index := range EffortMappingMaxEntries + 1 {
		tooMany[string(rune('a'+index%26))+string(rune('a'+index/26))] = "high"
	}

	for _, testCase := range []struct {
		name     string
		mappings map[string]string
	}{
		{"a value longer than the column expects",
			map[string]string{"max": "0123456789012345678901234567890123"}},
		{"a control character that would not survive the wire",
			map[string]string{"max": "xh\nigh"}},
		{"more entries than any provider has efforts", tooMany},
		{"two keys that normalize to the same effort",
			map[string]string{"MAX": "xhigh", "max": "high"}},
	} {
		input := validUpstreamIn()
		input.EffortMappings = testCase.mappings
		if err := input.Validate(); err == nil {
			t.Errorf("%s was accepted", testCase.name)
		}
	}
}

// Every field of a replacing update is either required or has a meaning when
// left out. A field added to the struct and to neither list would be filled
// with a default on every PUT that predates it.
func TestEveryUpdateFieldIsClassified(t *testing.T) {
	var fields []string
	var collect func(reflect.Type)
	collect = func(kind reflect.Type) {
		for i := range kind.NumField() {
			field := kind.Field(i)
			if field.Anonymous {
				collect(field.Type)
				continue
			}
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if name != "" && name != "-" {
				fields = append(fields, name)
			}
		}
	}
	collect(reflect.TypeFor[UpstreamUpdate]())

	classified := slices.Concat(upstreamUpdateRequired, upstreamUpdateOptional)
	slices.Sort(fields)
	slices.Sort(classified)
	if !slices.Equal(fields, classified) {
		t.Errorf("fields %v, classified %v", fields, classified)
	}
}

// jsonFields lists a struct's json names, embedded structs flattened.
func jsonFields(kind reflect.Type) []string {
	var fields []string
	for i := range kind.NumField() {
		field := kind.Field(i)
		if field.Anonymous {
			fields = append(fields, jsonFields(field.Type)...)
			continue
		}
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name != "" && name != "-" {
			fields = append(fields, name)
		}
	}
	return fields
}

// Every field of a token edit is either required or has a meaning when left
// out, for the same reason as a channel's.
func TestEveryTokenUpdateFieldIsClassified(t *testing.T) {
	fields := jsonFields(reflect.TypeFor[APITokenUpdateIn]())
	classified := slices.Concat(tokenUpdateRequired, tokenUpdateOptional)
	slices.Sort(fields)
	slices.Sort(classified)
	if !slices.Equal(fields, classified) {
		t.Errorf("fields %v, classified %v", fields, classified)
	}
}

func TestMissingTokenFieldsAcceptsNullOnlyWhereItMeansSomething(t *testing.T) {
	body := map[string]json.RawMessage{}
	for _, name := range tokenUpdateRequired {
		body[name] = json.RawMessage(`null`)
	}
	missing := MissingTokenFields(body)
	for _, name := range []string{"expires_at", "rate_limit"} {
		if slices.Contains(missing, name) {
			t.Errorf("%s may be null", name)
		}
	}
	for _, name := range []string{"group_id", "allowed_models", "name"} {
		if !slices.Contains(missing, name) {
			t.Errorf("a null %s was accepted", name)
		}
	}
}

func TestMissingUpstreamFieldsCountsNullAsMissing(t *testing.T) {
	body := map[string]json.RawMessage{}
	for _, name := range upstreamUpdateRequired {
		body[name] = json.RawMessage(`[]`)
	}
	if missing := MissingUpstreamFields(body); len(missing) != 0 {
		t.Fatalf("complete body reported missing %v", missing)
	}

	delete(body, "enabled")
	body["priority"] = json.RawMessage(`null`)
	body["rate_limit"] = json.RawMessage(`null`)
	if missing := MissingUpstreamFields(body); !slices.Equal(missing, []string{"priority", "enabled"}) {
		t.Errorf("missing = %v, want [priority enabled]: rate_limit may be null", missing)
	}
}

// The stored column holds numbers, but the console's text field and a
// hand-edited export both produce a quoted digit. Refusing one would fail a
// whole channel over punctuation.
func TestValidateAcceptsQuotedStatusCodeValues(t *testing.T) {
	var mappings StatusCodeMappings
	if err := json.Unmarshal([]byte(`{"429":"503"}`), &mappings); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got := mappings["429"]; got != 503 {
		t.Errorf("status code mappings = %v, want 429 mapped to 503", mappings)
	}
}

// Whatever spelling came in, what is stored is a number: the proxy looks the
// rewrite up by int and the console renders it.
func TestValidateNormalizesStatusCodeMappings(t *testing.T) {
	input := validUpstreamIn()
	if err := json.Unmarshal([]byte(`{" 429 ":" 503 "}`), &input.StatusCodeMappings); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if err := input.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if got := input.StatusCodeMappings["429"]; got != 503 {
		t.Errorf("status code mappings = %v, want 429 mapped to 503", input.StatusCodeMappings)
	}
}

func TestValidateRejectsUnusableStatusCodeMappings(t *testing.T) {
	tooMany := StatusCodeMappings{}
	for index := range StatusCodeMappingMaxEntries + 1 {
		tooMany[strconv.Itoa(201+index)] = 503
	}

	for _, testCase := range []struct {
		name     string
		mappings StatusCodeMappings
	}{
		{"a key that is not a code", StatusCodeMappings{"teapot": 503}},
		// Rewriting a success is not a use this gateway has: 200 is below the
		// failure range the field exists for.
		{"a success as the source", StatusCodeMappings{"200": 503}},
		{"a source above the HTTP range", StatusCodeMappings{"600": 503}},
		{"a target below the HTTP range", StatusCodeMappings{"429": 199}},
		{"a target above the HTTP range", StatusCodeMappings{"429": 600}},
		// These promise a body-less or partial response; a failed request
		// rewritten onto one would tell the client it has nothing to read.
		{"a body-less target", StatusCodeMappings{"429": 204}},
		{"a partial-content target", StatusCodeMappings{"429": 206}},
		{"a not-modified target", StatusCodeMappings{"429": 304}},
		{"more entries than any channel has failures", tooMany},
	} {
		input := validUpstreamIn()
		input.StatusCodeMappings = testCase.mappings
		if err := input.Validate(); err == nil {
			t.Errorf("%s was accepted: %v", testCase.name, testCase.mappings)
		}
	}
}

// A row the operator has only half typed must not refuse the rest of the form:
// the console posts the whole table on every save.
func TestValidateDropsEmptyStatusCodeMappings(t *testing.T) {
	input := validUpstreamIn()
	input.StatusCodeMappings = StatusCodeMappings{"429": 503, "": 500}

	if err := input.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if len(input.StatusCodeMappings) != 1 || input.StatusCodeMappings["429"] != 503 {
		t.Errorf("status code mappings = %v, want only the complete entry", input.StatusCodeMappings)
	}
}

// Routing, channel health and the log all run on the upstream's own code, so a
// rewrite is only ever what the client reads.
func TestRewriteStatusCodeOnlyForConfiguredCodes(t *testing.T) {
	mappings := StatusCodeMappings{"429": 503, "499": 503, "502": 503}
	for _, testCase := range []struct {
		name string
		code int
		want int
	}{
		{"a configured failure", 429, 503},
		{"another configured failure", 499, 503},
		{"a code with no entry", 500, 500},
		{"a success with no entry", 200, 200},
	} {
		if got := RewriteStatusCode(mappings, testCase.code); got != testCase.want {
			t.Errorf("%s: %d -> %d, want %d", testCase.name, testCase.code, got, testCase.want)
		}
	}
	if got := RewriteStatusCode(nil, 429); got != 429 {
		t.Errorf("no table rewrote 429 to %d", got)
	}
}

// A table stored by an older build, or one hand-edited into nonsense, must not
// take the channel out of service: it reads as "forward the upstream's code".
func TestParseStatusCodeMappingsReadsOnlyUsableTables(t *testing.T) {
	if got := ParseStatusCodeMappings("{}"); got != nil {
		t.Errorf("an empty table parsed as %v", got)
	}
	if got := ParseStatusCodeMappings(""); got != nil {
		t.Errorf("an absent table parsed as %v", got)
	}
	if got := ParseStatusCodeMappings("{not json"); got != nil {
		t.Errorf("a malformed table parsed as %v", got)
	}
	got := ParseStatusCodeMappings(`{"429":503}`)
	if len(got) != 1 || got["429"] != 503 {
		t.Errorf("parsed %v, want 429 mapped to 503", got)
	}
	// The production column stores numbers; a quoted one is still readable.
	got = ParseStatusCodeMappings(`{"502":"503"}`)
	if len(got) != 1 || got["502"] != 503 {
		t.Errorf("quoted spelling parsed as %v, want 502 mapped to 503", got)
	}
	// A stored target the field would refuse to save today still may not rewrite
	// onto a body-less code.
	if got := RewriteStatusCode(StatusCodeMappings{"429": 204}, 429); got != 429 {
		t.Errorf("a stored 204 target rewrote 429 to %d", got)
	}
}
