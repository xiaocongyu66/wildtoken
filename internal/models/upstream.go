package models

import (
	"bytes"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// UpstreamRow mirrors a row of the `upstreams` table.
type UpstreamRow struct {
	ID             int64
	Name           string
	BaseURL        string
	APIKey         *string
	ModelNames     string // JSON array string "[]"
	ModelPrefixes  string // JSON array string "[]"
	ModelMappings  string // JSON object string "{}"
	EffortMappings string // JSON object string "{}"
	// StatusCodeMappings rewrites the status code a client receives, as a JSON
	// object keyed by the upstream's code ("429":"503").
	StatusCodeMappings string // JSON object string "{}"
	Priority           int32
	Weight             int64
	AutoWeightEnabled  int64 // 0 or 1
	Enabled            int64 // 0 or 1
	// Archived parks a channel out of routing without deleting it, and is why
	// enabled is forced to 0 while it is set.
	Archived int64 // 0 or 1
	// What enabled was when the channel was archived, or NULL when it is not.
	// Unarchiving restores this, so a channel that was already off does not
	// come back routing.
	ArchivedPrevEnabled *int64
	ExtraHeaders        string
	TimeoutSeconds      float64
	// RateLimit is the stored rate expression ("100/m"), nil when unlimited.
	RateLimit *string
	CreatedAt string
	UpdatedAt string
}

// UpstreamIn is the create payload for an upstream.
type UpstreamIn struct {
	Name          string            `json:"name"`
	BaseURL       string            `json:"base_url"`
	APIKey        *string           `json:"api_key"`
	ModelNames    []string          `json:"model_names"`
	ModelPrefixes []string          `json:"model_prefixes"`
	ModelMappings map[string]string `json:"model_mappings"`
	// EffortMappings rewrites the reasoning effort a downstream request asked
	// for into the value this channel's upstream should be sent, keyed by the
	// downstream value in lower case ("max" -> "xhigh"). An effort with no
	// entry here is forwarded unchanged.
	EffortMappings map[string]string `json:"effort_mappings"`
	// StatusCodeMappings rewrites the status code this channel's clients see,
	// keyed by the code the upstream answered with ("429" -> 503). Routing,
	// channel health and the log keep the upstream's own verdict; only the code
	// written back to the caller changes.
	StatusCodeMappings StatusCodeMappings `json:"status_code_mappings"`
	Priority           int32             `json:"priority"`
	Weight             int64             `json:"weight"`
	AutoWeightEnabled  bool              `json:"auto_weight_enabled"`
	Enabled            bool              `json:"enabled"`
	ExtraHeaders       map[string]string `json:"extra_headers"`
	TimeoutSeconds     *float64          `json:"timeout_seconds"`
	RateLimit          *string           `json:"rate_limit"`
	// GroupIDs are the groups this channel serves. An empty selection falls
	// back to the default group, because a channel in no group is unreachable.
	GroupIDs []int64 `json:"group_ids"`
	// Archived is the state a write carries, applied in the same transaction:
	// nil leaves it as it is. An undo re-creates an archived channel with it,
	// never visible unarchived in between.
	Archived *bool `json:"archived"`
}

// DefaultUpstreamIn supplies the field defaults serde applied when a key is absent.
func DefaultUpstreamIn() UpstreamIn {
	return UpstreamIn{
		ModelNames:         []string{},
		ModelPrefixes:      []string{},
		ModelMappings:      map[string]string{},
		EffortMappings:     map[string]string{},
		StatusCodeMappings: StatusCodeMappings{},
		Priority:           100,
		Weight:             100,
		AutoWeightEnabled:  true,
		Enabled:            true,
		ExtraHeaders:       map[string]string{},
	}
}

const (
	// UpstreamNameMaxChars bounds a channel name, matching the limit tokens use.
	UpstreamNameMaxChars = 80
	// UpstreamMaxTimeoutSeconds bounds a channel's per-request timeout.
	//
	// The value is multiplied by a second's worth of nanoseconds to make a
	// Duration, so an unchecked one overflows int64 and lands on a negative
	// duration — which fires its timer immediately and fails every request the
	// channel is given, reported as an upstream timeout rather than as the
	// configuration error it is.
	UpstreamMaxTimeoutSeconds = 3600
)

// Validate rejects weights outside the range the schema also enforces, a base
// URL the gateway could not forward to, and a name or timeout the rest of the
// service cannot work with.
func (u *UpstreamIn) Validate() error {
	name := strings.TrimSpace(u.Name)
	if name == "" || utf8.RuneCountInString(name) > UpstreamNameMaxChars {
		return ErrString("channel name must be between 1 and 80 characters")
	}
	if strings.ContainsFunc(name, unicode.IsControl) {
		return ErrString("channel name must not contain control characters")
	}
	u.Name = name

	if u.Weight < 0 || u.Weight > 10000 {
		return ErrString("weight must be between 0 and 10000")
	}
	// A nil timeout means "use the service default"; a stored zero means the
	// same thing to the proxy, so only a positive value is bounded here.
	if u.TimeoutSeconds != nil {
		seconds := *u.TimeoutSeconds
		if seconds < 0 || seconds > UpstreamMaxTimeoutSeconds {
			return ErrString("timeout_seconds must be between 0 and 3600")
		}
	}
	normalized, err := ValidateBaseURL(u.BaseURL)
	if err != nil {
		return err
	}
	u.BaseURL = normalized
	if _, err := u.NormalizedRateLimit(); err != nil {
		return err
	}
	if err := u.normalizeEffortMappings(); err != nil {
		return err
	}
	if err := u.normalizeStatusCodeMappings(); err != nil {
		return err
	}
	return nil
}

const (
	// EffortMappingMaxEntries bounds how many effort rewrites a channel stores.
	// The set of efforts any provider accepts is small, so a larger table is a
	// mistake rather than a configuration.
	EffortMappingMaxEntries = 32
	// EffortValueMaxChars bounds one side of an effort rewrite.
	EffortValueMaxChars = 32
)

// normalizeEffortMappings trims the stored rewrites and lower-cases their keys,
// so a request asking for "MAX" is matched by an entry written as "max".
//
// The value keeps the case it was written in: it goes upstream verbatim, and
// providers do accept mixed-case effort names.
func (u *UpstreamIn) normalizeEffortMappings() error {
	if len(u.EffortMappings) == 0 {
		return nil
	}
	if len(u.EffortMappings) > EffortMappingMaxEntries {
		return ErrString("effort_mappings must have at most 32 entries")
	}

	normalized := make(map[string]string, len(u.EffortMappings))
	for from, to := range u.EffortMappings {
		key := strings.ToLower(strings.TrimSpace(from))
		value := strings.TrimSpace(to)
		// An empty side is dropped rather than refused: the console sends the
		// whole table on every save, and a half-typed row should not block the
		// rest of the form from being stored.
		if key == "" || value == "" {
			continue
		}
		if utf8.RuneCountInString(key) > EffortValueMaxChars ||
			utf8.RuneCountInString(value) > EffortValueMaxChars {
			return ErrString("effort_mappings values must be at most 32 characters")
		}
		if strings.ContainsFunc(key, unicode.IsControl) ||
			strings.ContainsFunc(value, unicode.IsControl) {
			return ErrString("effort_mappings must not contain control characters")
		}
		if existing, present := normalized[key]; present && existing != value {
			return ErrString("effort_mappings has conflicting entries for " + key)
		}
		normalized[key] = value
	}
	u.EffortMappings = normalized
	return nil
}

const (
	// StatusCodeMappingMaxEntries bounds how many status rewrites a channel
	// stores. A chain that needs more than this is not configured, it is
	// transcribed.
	StatusCodeMappingMaxEntries = 64
)

// StatusCodeMappings rewrites the status code a client receives, keyed by the
// code the upstream answered with: {"429": 503}.
//
// The stored form is an object of numbers. Numeric strings are accepted on the
// way in because the console's text field, an export written by hand and an
// older row all produce them, and refusing a quote would fail a whole channel
// over punctuation. Everything written back out is a number.
type StatusCodeMappings map[string]int

// UnmarshalJSON accepts both `{"429":503}` and `{"429":"503"}`.
func (m *StatusCodeMappings) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*m = nil
		return nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return err
	}
	parsed := make(StatusCodeMappings, len(raw))
	for key, value := range raw {
		code, err := parseStatusCodeValue(value)
		if err != nil {
			return ErrString("status_code_mappings value for " + key + " is not an HTTP status code")
		}
		parsed[key] = code
	}
	*m = parsed
	return nil
}

func parseStatusCodeValue(raw json.RawMessage) (int, error) {
	// Quotes come off before the padding is trimmed: the console's text field
	// sends " 503 " and trimming first would leave the spaces inside the quotes
	// for Atoi to choke on.
	text := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	return strconv.Atoi(strings.TrimSpace(text))
}

// statusCodeTargetAllowed reports whether a rewrite may land on this code.
//
// 204, 205, 206 and 304 are excluded because those codes promise a body-less or
// partial response: rewriting a failed request onto one of them would tell the
// client "no content" about a request that has an error body to read.
func statusCodeTargetAllowed(code int) bool {
	if code < 200 || code > 599 {
		return false
	}
	switch code {
	case 204, 205, 206, 304:
		return false
	}
	return true
}

// normalizeStatusCodeMappings trims the stored rewrites and refuses anything
// that would not make sense as a rewrite.
//
// Keys are the codes the upstream answered with — a failure range starting at
// 201, because rewriting a success is not a use this gateway has. Values are what
// the client should see instead. A row with an empty side is dropped rather than
// refused, for the same reason effort mappings do it: the console sends the whole
// table on every save, and a half-typed row must not refuse the rest of the form.
func (u *UpstreamIn) normalizeStatusCodeMappings() error {
	if len(u.StatusCodeMappings) == 0 {
		return nil
	}
	if len(u.StatusCodeMappings) > StatusCodeMappingMaxEntries {
		return ErrString("status_code_mappings must have at most 64 entries")
	}

	normalized := make(StatusCodeMappings, len(u.StatusCodeMappings))
	for from, target := range u.StatusCodeMappings {
		key := strings.TrimSpace(from)
		if key == "" {
			continue
		}
		source, err := strconv.Atoi(key)
		if err != nil {
			return ErrString("status_code_mappings keys must be HTTP status codes, got " + key)
		}
		if source < 201 || source > 599 {
			return ErrString("status_code_mappings source must be between 201 and 599, got " + key)
		}
		if !statusCodeTargetAllowed(target) {
			return ErrString("status_code_mappings target must be between 200 and 599, excluding 204, 205, 206 and 304, got " + strconv.Itoa(target))
		}
		canonical := strconv.Itoa(source)
		if existing, present := normalized[canonical]; present && existing != target {
			return ErrString("status_code_mappings has conflicting entries for " + canonical)
		}
		normalized[canonical] = target
	}
	u.StatusCodeMappings = normalized
	return nil
}

// RewriteStatusCode applies the channel's rewrite table and returns the code to
// write back to the client. A code with no entry is returned unchanged.
//
// Routing already happened by the time this runs: the attempt was judged, the
// channel's health recorded and the log entry written with the upstream's own
// code. Only what the caller reads is rewritten, so a channel configured to
// answer 503 for a 429 still counts as rate-limited for routing — it just stops
// telling the client so.
func RewriteStatusCode(mappings StatusCodeMappings, code int) int {
	if len(mappings) == 0 {
		return code
	}
	if target, ok := mappings[strconv.Itoa(code)]; ok && statusCodeTargetAllowed(target) {
		return target
	}
	return code
}

// ParseStatusCodeMappings reads a stored rewrite table. A malformed table is an
// empty one: a channel keeps routing with the codes its upstream sends rather
// than failing every request it serves.
func ParseStatusCodeMappings(raw string) StatusCodeMappings {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" || trimmed == "null" {
		return nil
	}
	var parsed StatusCodeMappings
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return nil
	}
	if len(parsed) == 0 {
		return nil
	}
	return parsed
}

// ValidateBaseURL checks that a channel's base URL is one the proxy can build a
// request from, and returns it trimmed.
//
// Nothing checked this before, so any string at all could be stored and was then
// concatenated into a request URL. That turned an operator's typo into a channel
// that fails at request time with an error about the URL rather than about the
// form, and left the scheme open to values the proxy has no business dialling.
//
// Addresses on the local machine and on private networks are deliberately
// allowed: a self-hosted model server is a first-class use of this gateway, and
// refusing them would break it for the sake of a restriction an operator with
// admin rights could lift anyway.
func ValidateBaseURL(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", ErrString("base_url is required")
	}
	if len(value) > 2048 {
		return "", ErrString("base_url must be at most 2048 bytes")
	}

	parsed, err := url.Parse(value)
	if err != nil {
		return "", ErrString("base_url is not a valid URL: " + err.Error())
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", ErrString("base_url must start with http:// or https://")
	}
	if parsed.Host == "" {
		return "", ErrString("base_url must include a host, for example https://api.example.com/v1")
	}
	// The path is concatenated onto, so a query or fragment here would end up in
	// the middle of the request URL rather than where it was written.
	if parsed.RawQuery != "" || parsed.ForceQuery {
		return "", ErrString("base_url must not carry a query string")
	}
	if parsed.Fragment != "" {
		return "", ErrString("base_url must not carry a fragment")
	}
	return value, nil
}

// NormalizedRateLimit validates the rate limit expression for storage.
func (u *UpstreamIn) NormalizedRateLimit() (*string, error) {
	return NormalizeRateLimit(u.RateLimit)
}

// Normalize replaces nil collections so callers can index them freely.
func (u *UpstreamIn) Normalize() {
	if u.ModelNames == nil {
		u.ModelNames = []string{}
	}
	if u.ModelPrefixes == nil {
		u.ModelPrefixes = []string{}
	}
	if u.ModelMappings == nil {
		u.ModelMappings = map[string]string{}
	}
	if u.EffortMappings == nil {
		u.EffortMappings = map[string]string{}
	}
	if u.StatusCodeMappings == nil {
		u.StatusCodeMappings = StatusCodeMappings{}
	}
	if u.ExtraHeaders == nil {
		u.ExtraHeaders = map[string]string{}
	}
	if u.GroupIDs == nil {
		u.GroupIDs = []int64{}
	}
}

// UpstreamUpdate is the replace payload; ClearAPIKey removes a stored key.
type UpstreamUpdate struct {
	UpstreamIn
	ClearAPIKey bool `json:"clear_api_key"`
}

// upstreamUpdateRequired are the fields a replacing update must carry as values.
// Decoded from their absence, a missing enabled switched a disabled channel back
// on and a missing group_ids moved it to the default group. rate_limit may be
// null: that is how unlimited is said.
var upstreamUpdateRequired = []string{
	"name", "base_url", "model_names", "model_prefixes", "model_mappings",
	"effort_mappings", "status_code_mappings", "priority", "weight",
	"auto_weight_enabled", "enabled", "extra_headers", "rate_limit", "group_ids",
}

// upstreamUpdateOptional may be left out: a missing key, timeout or archive
// keeps the stored one, and clear_api_key defaults to false.
var upstreamUpdateOptional = []string{"api_key", "timeout_seconds", "clear_api_key", "archived"}

// MissingUpstreamFields names the required fields a replacing update left out
// or sent as null.
func MissingUpstreamFields(body map[string]json.RawMessage) []string {
	var missing []string
	for _, name := range upstreamUpdateRequired {
		value, ok := body[name]
		if !ok || (name != "rate_limit" && bytes.Equal(bytes.TrimSpace(value), []byte("null"))) {
			missing = append(missing, name)
		}
	}
	return missing
}

// UpstreamEnabledIn toggles a channel.
//
// The field is a pointer so that "not mentioned" is distinguishable from
// "false". As a plain bool, a body of {} decoded to false and disabled the
// channel — as did a misspelled key — with nothing reported to the caller who
// meant the opposite. Rejecting unknown fields alone does not cover {}, which
// carries no unknown field at all.
type UpstreamEnabledIn struct {
	Enabled *bool `json:"enabled"`
}

// UpstreamArchivedIn parks a channel out of routing, or puts it back.
//
// The field is a pointer for the same reason UpstreamEnabledIn's is: a body
// that names nothing would otherwise archive the channel by accident.
type UpstreamArchivedIn struct {
	Archived *bool `json:"archived"`
}

// Value returns the requested state, or an error when the body named none.
func (u *UpstreamArchivedIn) Value() (bool, error) {
	if u.Archived == nil {
		return false, ErrString("archived is required")
	}
	return *u.Archived, nil
}

// Value returns the requested state, or an error when the body named none.
func (u *UpstreamEnabledIn) Value() (bool, error) {
	if u.Enabled == nil {
		return false, ErrString("enabled is required")
	}
	return *u.Enabled, nil
}

// UpstreamPriorityIn sets a channel's routing priority. The field is a pointer
// for the same reason UpstreamEnabledIn's is.
type UpstreamPriorityIn struct {
	Priority *int32 `json:"priority"`
}

// Value returns the requested priority, or an error when the body named none.
func (u *UpstreamPriorityIn) Value() (int32, error) {
	if u.Priority == nil {
		return 0, ErrString("priority is required")
	}
	return *u.Priority, nil
}

// UpstreamOut is the list representation; the API key is never included.
type UpstreamOut struct {
	ID             int64             `json:"id"`
	Name           string            `json:"name"`
	BaseURL        string            `json:"base_url"`
	APIKeySet      bool              `json:"api_key_set"`
	ModelNames     []string          `json:"model_names"`
	ModelPrefixes  []string          `json:"model_prefixes"`
	ModelMappings  map[string]string `json:"model_mappings"`
	EffortMappings map[string]string `json:"effort_mappings"`
	// StatusCodeMappings is what the console renders in the channel's status
	// code table, keyed by the upstream code.
	StatusCodeMappings StatusCodeMappings `json:"status_code_mappings"`
	Priority           int32              `json:"priority"`
	Weight             int64             `json:"weight"`
	AutoWeightEnabled  bool              `json:"auto_weight_enabled"`
	Enabled            bool              `json:"enabled"`
	// Archived is why an archived channel also reads as disabled: parking one
	// out of routing turns it off.
	Archived                       bool              `json:"archived"`
	ExtraHeaders                   map[string]string `json:"extra_headers"`
	TimeoutSeconds                 float64           `json:"timeout_seconds"`
	RateLimit                      *string           `json:"rate_limit"`
	CreatedAt                      string            `json:"created_at"`
	UpdatedAt                      string            `json:"updated_at"`
	RuntimeHealthScore             int64             `json:"runtime_health_score"`
	EffectiveWeight                float64           `json:"effective_weight"`
	HealthRecoveryRemainingSeconds *int64            `json:"health_recovery_remaining_seconds,omitempty"`
	GroupIDs                       []int64           `json:"group_ids"`
	// EnabledBeforeArchive is what unarchiving restores, set only while
	// archived. An undo or an export carries it, so the channel comes back as
	// it was rather than disabled.
	EnabledBeforeArchive *bool `json:"enabled_before_archive,omitempty"`
}

// ExportUpstreamsRequest is the request payload for /api/admin/upstreams/export.
type ExportUpstreamsRequest struct {
	IDs            []int64 `json:"ids"`
	IncludeAPIKeys bool    `json:"include_api_keys"`
}

// ChannelExportItem is one channel in an export document.
type ChannelExportItem struct {
	Name           string            `json:"name"`
	BaseURL        string            `json:"base_url"`
	APIKey         *string           `json:"api_key,omitempty"`
	ModelNames     []string          `json:"model_names"`
	ModelPrefixes  []string          `json:"model_prefixes"`
	ModelMappings  map[string]string `json:"model_mappings"`
	EffortMappings map[string]string `json:"effort_mappings,omitempty"`
	// StatusCodeMappings travels with an export so a restored channel keeps the
	// codes its clients were given.
	StatusCodeMappings StatusCodeMappings `json:"status_code_mappings,omitempty"`
	Priority           int32             `json:"priority"`
	Weight             int64             `json:"weight"`
	AutoWeightEnabled  bool              `json:"auto_weight_enabled"`
	Enabled            bool              `json:"enabled"`
	ExtraHeaders       map[string]string `json:"extra_headers"`
	TimeoutSeconds     *float64          `json:"timeout_seconds"`
	RateLimit          *string           `json:"rate_limit,omitempty"`
	GroupIDs           []int64           `json:"group_ids"`
	// GroupNames name the same groups. Ids differ between instances, so an
	// import binds by name when it has one; GroupIDs serve older documents.
	GroupNames []string `json:"group_names,omitempty"`
	// Archived is nil in older documents, and an import then leaves an
	// existing channel's state alone.
	Archived *bool `json:"archived,omitempty"`
	// EnabledBeforeArchive is what unarchiving restores. enabled is always
	// false for an archived channel, so without it one came back disabled.
	EnabledBeforeArchive *bool `json:"enabled_before_archive,omitempty"`
}

// UnmarshalJSON starts an imported channel from the defaults a created one
// gets. Decoded onto the zero value, a document that left fields out stored a
// disabled channel with weight 0 and priority 0, and null model lists the
// console could not render. A missing timeout stays nil, so the channel takes
// the service default as a created one does.
func (c *ChannelExportItem) UnmarshalJSON(data []byte) error {
	type plain ChannelExportItem
	defaults := DefaultUpstreamIn()
	item := plain{
		ModelNames:         defaults.ModelNames,
		ModelPrefixes:      defaults.ModelPrefixes,
		ModelMappings:      defaults.ModelMappings,
		EffortMappings:     defaults.EffortMappings,
		StatusCodeMappings: defaults.StatusCodeMappings,
		Priority:           defaults.Priority,
		Weight:             defaults.Weight,
		AutoWeightEnabled:  defaults.AutoWeightEnabled,
		Enabled:            defaults.Enabled,
		ExtraHeaders:       defaults.ExtraHeaders,
	}
	if err := json.Unmarshal(data, &item); err != nil {
		return err
	}
	*c = ChannelExportItem(item)
	return nil
}

// ExportUpstreamsResponse is the response envelope for /api/admin/upstreams/export.
type ExportUpstreamsResponse struct {
	Kind       string              `json:"kind"`
	Version    int                 `json:"version"`
	ExportedAt string              `json:"exported_at"`
	Channels   []ChannelExportItem `json:"channels"`
}

// ImportUpstreamsRequest is the request payload for /api/admin/upstreams/import.
type ImportUpstreamsRequest struct {
	Kind     string              `json:"kind"`
	Version  int                 `json:"version"`
	Channels []ChannelExportItem `json:"channels"`
	Mode     string              `json:"mode"` // "skip" or "overwrite"
}

// ImportResultItem represents one channel's import outcome.
type ImportResultItem struct {
	Name    string  `json:"name"`
	Action  string  `json:"action"` // "created", "updated", "skipped", "failed"
	Message *string `json:"message,omitempty"`
}

// ImportUpstreamsResponse is the response body for /api/admin/upstreams/import.
type ImportUpstreamsResponse struct {
	Created int                `json:"created"`
	Updated int                `json:"updated"`
	Skipped int                `json:"skipped"`
	Failed  int                `json:"failed"`
	Items   []ImportResultItem `json:"items"`
}

// UpstreamDetailOut adds the channel's API key for the single-item endpoint,
// which the console's edit form needs in order to save the channel back.
//
// The key is stored as written — nothing in this service encrypts it — so this
// endpoint hands out a credential in the clear to anyone holding the admin
// token.
type UpstreamDetailOut struct {
	ID                             int64             `json:"id"`
	Name                           string            `json:"name"`
	BaseURL                        string            `json:"base_url"`
	APIKey                         *string           `json:"api_key"`
	APIKeySet                      bool              `json:"api_key_set"`
	ModelNames                     []string          `json:"model_names"`
	ModelPrefixes                  []string          `json:"model_prefixes"`
	ModelMappings                  map[string]string `json:"model_mappings"`
	EffortMappings                 map[string]string `json:"effort_mappings"`
	StatusCodeMappings             StatusCodeMappings `json:"status_code_mappings"`
	Priority                       int32             `json:"priority"`
	Weight                         int64             `json:"weight"`
	AutoWeightEnabled              bool              `json:"auto_weight_enabled"`
	Enabled                        bool              `json:"enabled"`
	ExtraHeaders                   map[string]string `json:"extra_headers"`
	TimeoutSeconds                 float64           `json:"timeout_seconds"`
	RateLimit                      *string           `json:"rate_limit"`
	CreatedAt                      string            `json:"created_at"`
	UpdatedAt                      string            `json:"updated_at"`
	RuntimeHealthScore             int64             `json:"runtime_health_score"`
	EffectiveWeight                float64           `json:"effective_weight"`
	HealthRecoveryRemainingSeconds *int64            `json:"health_recovery_remaining_seconds,omitempty"`
	GroupIDs                       []int64           `json:"group_ids"`
	// Archived lets the edit form say that enabled cannot change while the
	// channel is parked; the undo of a delete re-creates it with both.
	Archived             bool  `json:"archived"`
	EnabledBeforeArchive *bool `json:"enabled_before_archive,omitempty"`
}
