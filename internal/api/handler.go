// Package api implements the HTTP handler for the mermaid-lint service.
package api

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/CyanAutomation/merm8/internal/engine"
	"github.com/CyanAutomation/merm8/internal/model"
	"github.com/CyanAutomation/merm8/internal/output/sarif"
	"github.com/CyanAutomation/merm8/internal/parser"
	"github.com/CyanAutomation/merm8/internal/rules"
	"github.com/CyanAutomation/merm8/internal/telemetry"
)

const maxAnalyzeBodyBytes int64 = 1 << 20 // 1 MiB

const (
	defaultBenchmarkHTMLPath      = "/app/benchmark.html"
	benchmarkHTMLPathEnvVar       = "MERM8_BENCHMARK_HTML_PATH"
	benchmarkStatusHeader         = "X-Merm8-Benchmark-Status"
	benchmarkStatusGenerated      = "generated"
	benchmarkStatusPlaceholder    = "placeholder"
	benchmarkPlaceholderSignature = "benchmark.html was not pre-generated"
)

// serverBusyRetryAfterSeconds defines the stable API contract for 503 server_busy
// responses on analyze endpoints. Clients should combine this floor with
// jittered exponential backoff to avoid synchronized retries.
const serverBusyRetryAfterSeconds = 1

const (
	legacyAnalyzeSunsetHeader      = "Tue, 30 Jun 2026 23:59:59 GMT"
	legacyAnalyzeSuccessorDocLink  = `</v1/docs#/Linting/post_v1_analyze>; rel="successor-version"`
	v1AnalyseDeprecationWarning    = `299 - "POST /v1/analyse is deprecated; use POST /v1/analyze. Planned removal in v1.2.0 (Q2 2026)."`
	v1AnalyseRawDeprecationWarning = `299 - "POST /v1/analyse/raw is deprecated; use POST /v1/analyze/raw. Planned removal in v1.2.0 (Q2 2026)."`
)

const (
	legacySchemaVersionWarningMessage = `legacy key config.schema_version is deprecated; use config.schema-version. Example: {"config":{"schema-version":"v1","rules":{"max-fanout":{"limit":3}}}}`
	legacyUnversionedRulesWarning     = `legacy unversioned config shape is deprecated; add config.schema-version and keep rules under config.rules. Example: {"config":{"schema-version":"v1","rules":{"max-fanout":{"limit":3}}}}`
	legacyFlatConfigWarning           = `legacy flat config shape is deprecated; move rule settings under config.rules and add config.schema-version. Example: {"config":{"schema-version":"v1","rules":{"max-fanout":{"limit":3}}}}`
	legacyOptionKeyWarningTemplate    = `legacy key config.%s.%s is deprecated; use config.%s.%s. Example: {"%s": ["node:A"]}`
)

var defaultStrictConfigSchema atomic.Bool

var errInvalidRequest = errors.New("invalid request")
var errParserUnavailable = errors.New("parser dependency unavailable")

//go:embed swagger.html
var swaggerHTML []byte

//go:embed swagger-tester.js
var swaggerTesterJS []byte

// ParserInterface defines the contract for parsing Mermaid code.
// It allows dependency injection of mock parsers in tests.
type ParserInterface interface {
	Parse(code string) (*model.Diagram, *parser.SyntaxError, error)
}

// VersionInfoProvider can be implemented by parser dependencies that expose runtime versions.
type VersionInfoProvider interface {
	VersionInfo() (*parser.VersionInfo, error)
}

// TimeoutProvider can be implemented by parser dependencies that expose configured timeout.
type TimeoutProvider interface {
	Timeout() time.Duration
}

// ReadinessChecker can be implemented by parser dependencies that support
// lightweight readiness validation (e.g., binary/script availability checks).
type ReadinessChecker interface {
	Ready() error
}

// ParserWithConfig can parse Mermaid with per-request execution settings.
type ParserWithConfig interface {
	ParseWithConfig(string, parser.Config) (*model.Diagram, *parser.SyntaxError, error)
}

// ParserConfigProvider can be implemented by parser dependencies that expose
// their current effective execution settings.
type ParserConfigProvider interface {
	ParserConfig() parser.Config
}

// ParserCacheMetricsSetter can be implemented by parsers that expose cache telemetry hooks.
type ParserCacheMetricsSetter interface {
	SetCacheMetrics(parser.CacheMetricsObserver)
}

type noopParser struct{}

func (noopParser) Parse(_ string) (*model.Diagram, *parser.SyntaxError, error) {
	return nil, nil, errParserUnavailable
}

// analyzeRequest is the JSON body accepted by POST /analyze.
type analyzeRequest struct {
	Code   string                 `json:"code"`
	Config json.RawMessage        `json:"config"`
	Parser *analyzeParserSettings `json:"parser,omitempty"`
}

func analysisResultCacheKey(diagram *model.Diagram, config rules.Config) string {
	payload, err := json.Marshal(struct {
		Diagram *model.Diagram `json:"diagram"`
		Config  rules.Config   `json:"config"`
	}{diagram, config})
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(payload)
	return fmt.Sprintf("%x", digest)
}

type analyzeParserSettings struct {
	TimeoutSeconds *int `json:"timeout_seconds,omitempty"`
	MaxOldSpaceMB  *int `json:"max_old_space_mb,omitempty"`
}

type validationError struct {
	Code      string
	Path      string
	Message   string
	Supported []string
	Hint      string
}

// extractAllowUnknownRulesFlag checks the allow-unknown-rules setting in the config JSON.
// Defaults to true (lenient mode) for backward compatibility; set to false for strict mode.
func extractAllowUnknownRulesFlag(raw json.RawMessage) bool {
	if raw == nil || len(raw) == 0 {
		return true // default: lenient mode
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return true // default: lenient mode on parse error
	}
	allowUnknown, ok := cfg["allow-unknown-rules"]
	if !ok {
		return true // default: lenient mode when flag not present
	}
	// If the value is not a bool, treat as true (lenient)
	boolVal, isBool := allowUnknown.(bool)
	if !isBool {
		return true
	}
	return boolVal // true for lenient, false for strict
}

// parseConfig validates config payloads.
// In strict mode, only canonical versioned payloads are accepted:
// {"schema-version":"v1","rules":{...}}.
// In lenient mode, unknown rule IDs are silently skipped with deprecation warnings
// instead of being rejected; this enables clients to send cross-diagram-type rules.
func parseConfig(raw json.RawMessage, knownRuleIDs map[string]struct{}, strict bool, lenient bool) (rules.Config, []string, *validationError) {
	if len(raw) == 0 {
		return rules.Config{}, nil, nil
	}

	var configValue any
	if err := json.Unmarshal(raw, &configValue); err != nil {
		return rules.Config{}, nil, &validationError{Code: "invalid_option", Path: "config", Message: "invalid config object"}
	}

	asMap, ok := configValue.(map[string]any)
	if !ok {
		return rules.Config{}, nil, &validationError{Code: "invalid_option", Path: "config", Message: "config must be object"}
	}
	// Treat allow-unknown-rules as a control key, not a rule ID.
	// It is consumed up front so both versioned and legacy/flat payloads
	// can include it without triggering unknown-option or rule-shape errors.
	delete(asMap, "allow-unknown-rules")

	rulePathPrefix := "config"
	deprecations := make([]string, 0, 2)

	schemaVersionValue, hasSchemaVersion := asMap["schema-version"]
	if legacySchemaVersionValue, hasLegacySchemaVersion := asMap["schema_version"]; hasLegacySchemaVersion {
		if strict {
			return rules.Config{}, nil, &validationError{Code: "deprecated_config_format", Path: "config.schema_version", Message: "config.schema_version is deprecated; use config.schema-version"}
		}
		schemaVersionValue = legacySchemaVersionValue
		hasSchemaVersion = true
		deprecations = append(deprecations, legacySchemaVersionWarningMessage)
	}

	if strict && !hasSchemaVersion {
		return rules.Config{}, nil, &validationError{Code: "deprecated_config_format", Path: "config", Message: "legacy unversioned config shape is deprecated; use config.schema-version and config.rules"}
	}

	rulesValue, hasTopLevelRules := asMap["rules"]

	if hasSchemaVersion {
		schemaVersion, ok := schemaVersionValue.(string)
		if !ok {
			return rules.Config{}, nil, &validationError{Code: "invalid_option", Path: "config.schema-version", Message: "config.schema-version must be string"}
		}
		if schemaVersion != rules.CurrentConfigSchemaVersion {
			return rules.Config{}, nil, &validationError{
				Code:      "unsupported_schema_version",
				Path:      "config.schema-version",
				Message:   "unsupported config schema-version: " + schemaVersion,
				Supported: []string{rules.CurrentConfigSchemaVersion},
			}
		}

		rulesMap := map[string]any{}
		if hasTopLevelRules {
			var ok bool
			rulesMap, ok = rulesValue.(map[string]any)
			if !ok {
				return rules.Config{}, nil, &validationError{Code: "invalid_option", Path: "config.rules", Message: "config.rules must be object"}
			}
		}
		for topLevelKey := range asMap {
			if topLevelKey != "schema-version" && topLevelKey != "rules" && !(topLevelKey == "schema_version" && !strict) {
				return rules.Config{}, nil, &validationError{
					Code:      "unknown_option",
					Path:      "config." + topLevelKey,
					Message:   "unknown option: " + topLevelKey,
					Supported: []string{"schema-version", "rules", "allow-unknown-rules"},
				}
			}
		}
		asMap = rulesMap
		rulePathPrefix = "config.rules"
	} else if hasTopLevelRules {
		if strict {
			return rules.Config{}, nil, &validationError{Code: "deprecated_config_format", Path: "config", Message: "legacy unversioned config shape is deprecated; use config.schema-version and config.rules"}
		}
		deprecations = append(deprecations, legacyUnversionedRulesWarning)

		rulesMap, ok := rulesValue.(map[string]any)
		if !ok {
			return rules.Config{}, nil, &validationError{Code: "invalid_option", Path: "config.rules", Message: "config.rules must be object"}
		}
		rulePathPrefix = "config.rules"
		asMap = rulesMap
	} else if strict {
		return rules.Config{}, nil, &validationError{Code: "deprecated_config_format", Path: "config", Message: "legacy unversioned config shape is deprecated; use config.schema-version and config.rules"}
	} else {
		deprecations = append(deprecations, legacyFlatConfigWarning)
	}

	registryByRuleID := rules.ConfigRegistryForRuleIDs(knownRuleIDs)

	// Build a normalized map using canonical rule IDs so that core/<id> aliases
	// (e.g. "core/max-fanout") are resolved to their bare IDs (e.g. "max-fanout")
	// before the registry lookup and final deserialization.
	normalizedRulesMap := make(map[string]any, len(asMap))
	for ruleID, ruleConfig := range asMap {
		ruleConfigMap, ok := ruleConfig.(map[string]any)
		if !ok {
			return rules.Config{}, nil, &validationError{Code: "invalid_option", Path: rulePathPrefix + "." + ruleID, Message: rulePathPrefix + "." + ruleID + " must be object"}
		}

		canonicalRuleID, _, normErr := rules.NormalizeConfigRuleID(ruleID, knownRuleIDs)
		if normErr != nil {
			if lenient {
				deprecations = append(deprecations, fmt.Sprintf("rule '%s' is not recognized and will be ignored; ensure it is a valid rule ID or applies to the diagram type being analyzed", ruleID))
				continue
			}
			return rules.Config{}, nil, &validationError{
				Code:      "unknown_rule",
				Path:      rulePathPrefix + "." + ruleID,
				Message:   "unknown rule: " + ruleID,
				Supported: sortedRuleIDs(knownRuleIDs),
			}
		}

		registry, ok := registryByRuleID[canonicalRuleID]
		if !ok {
			if lenient {
				deprecations = append(deprecations, fmt.Sprintf("rule '%s' is not recognized and will be ignored; ensure it is a valid rule ID or applies to the diagram type being analyzed", ruleID))
				continue
			}
			return rules.Config{}, nil, &validationError{
				Code:      "unknown_rule",
				Path:      rulePathPrefix + "." + ruleID,
				Message:   "unknown rule: " + ruleID,
				Supported: sortedRuleIDs(knownRuleIDs),
			}
		}

		for optionKey, optionValue := range ruleConfigMap {
			canonicalOptionKey := rules.NormalizeOptionKey(optionKey)
			if optionKey != canonicalOptionKey {
				deprecations = append(deprecations, fmt.Sprintf(legacyOptionKeyWarningTemplate, canonicalRuleID, optionKey, canonicalRuleID, canonicalOptionKey, canonicalOptionKey))
			}
			if !contains(registry.AllowedOptionKeys, canonicalOptionKey) {
				return rules.Config{}, nil, &validationError{
					Code:      "unknown_option",
					Path:      rulePathPrefix + "." + ruleID + "." + optionKey,
					Message:   "unknown option: " + optionKey,
					Supported: registry.AllowedOptionKeys,
				}
			}
			if err := rules.ValidateOption(canonicalRuleID, optionKey, optionValue); err != nil {
				return rules.Config{}, nil, &validationError{
					Code:    "invalid_option",
					Path:    rulePathPrefix + "." + ruleID + "." + optionKey,
					Message: "invalid option value for " + optionKey,
				}
			}
		}

		ruleConfigRaw, err := json.Marshal(ruleConfigMap)
		if err != nil {
			return rules.Config{}, nil, &validationError{Code: "invalid_option", Path: "config", Message: "invalid config object"}
		}
		normalizedRulesMap[canonicalRuleID] = json.RawMessage(ruleConfigRaw)
	}

	normalizedCfgRaw, err := json.Marshal(normalizedRulesMap)
	if err != nil {
		return rules.Config{}, nil, &validationError{Code: "invalid_option", Path: "config", Message: "invalid config object"}
	}

	var cfg rules.Config
	if err := json.Unmarshal(normalizedCfgRaw, &cfg); err != nil {
		return rules.Config{}, nil, &validationError{Code: "invalid_option", Path: "config", Message: "invalid config object"}
	}

	// Validate suppression selectors reference known rules (warnings, not errors)
	for ruleID, ruleConfig := range cfg {
		if suppSelectors, hasSuppression := ruleConfig["suppression-selectors"]; hasSuppression {
			// Convert interface{} to []string if possible
			if selectorArray, ok := suppSelectors.([]interface{}); ok {
				selectors := make([]string, 0, len(selectorArray))
				for _, sel := range selectorArray {
					if selStr, ok := sel.(string); ok {
						selectors = append(selectors, selStr)
					}
				}
				// Validate each selector
				for _, selector := range selectors {
					parsed, ok := rules.ParseSuppressionSelector(selector)
					if !ok {
						return rules.Config{}, nil, &validationError{
							Code:    "invalid_suppression_selector",
							Path:    rulePathPrefix + "." + ruleID + ".suppression-selectors",
							Message: "invalid suppression selector format: " + selector,
							Hint:    "valid formats: rule:*, node:ID, subgraph:NAME, file:*.js, or negation with ! prefix",
						}
					}

					// Validate rule selectors reference known rules (warnings)
					if parsed.Prefix == "rule" && parsed.Value != "*" {
						if _, exists := knownRuleIDs[parsed.Value]; !exists {
							deprecations = append(deprecations, "suppression selector references unknown rule: "+parsed.Value)
						}
					}
				}
			}
		}
	}

	return cfg, deprecations, nil
}

func sortedRuleIDs(knownRuleIDs map[string]struct{}) []string {
	supported := make([]string, 0, len(knownRuleIDs))
	for ruleID := range knownRuleIDs {
		supported = append(supported, ruleID)
	}
	sort.Strings(supported)
	return supported
}

func contains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

// readBody reads the entire request body into a byte slice.
func readBody(body io.ReadCloser) ([]byte, error) {
	defer body.Close()
	return io.ReadAll(body)
}

// parseRawMermaidInput attempts to parse JSON first, falling back to treating the entire input as raw mermaid code.
// It reports whether JSON decoding succeeded, whether JSON mode is missing a code value,
// and any JSON decode error encountered.
func parseRawMermaidInput(body []byte) (analyzeRequest, bool, bool, error) {
	var req analyzeRequest
	if err := json.Unmarshal(body, &req); err != nil {
		// Not JSON - treat entire body as raw mermaid code, preserving decode error for hint generation
		return analyzeRequest{Code: string(body)}, false, false, err
	}
	return req, true, req.Code == "", nil
}

// likelyJSONIntendedBody reports whether the trimmed request body appears to
// intentionally be JSON content.
func likelyJSONIntendedBody(body []byte) bool {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return false
	}
	return strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")
}

// syntaxErrorResponse mirrors parser.SyntaxError for the JSON response.
type syntaxErrorResponse struct {
	Message string `json:"message"`
	Line    int    `json:"line"`
	Column  int    `json:"column"`
}

// metricsResponse holds aggregate statistics about the diagram.
type metricsResponse struct {
	NodeCount             int                  `json:"node-count"`
	EdgeCount             int                  `json:"edge-count"`
	DisconnectedNodeCount int                  `json:"disconnected-node-count"`
	DuplicateNodeCount    int                  `json:"duplicate-node-count"`
	MaxFanin              int                  `json:"max-fanin"`
	MaxFanout             int                  `json:"max-fanout"`
	DiagramType           model.DiagramType    `json:"diagram-type"`
	Direction             string               `json:"direction,omitempty"`
	IssueCounts           *issueCountsResponse `json:"issue-counts,omitempty"`
}

// issueCountsResponse summarizes issue distribution from lint results.
type issueCountsResponse struct {
	BySeverity map[string]int `json:"by-severity"`
	ByRule     map[string]int `json:"by-rule"`
}

// analyzeResponse is returned by POST /analyze.
type responseWarning struct {
	Code        string `json:"code"`
	Message     string `json:"message"`
	Replacement string `json:"replacement"`
}

type responseMeta struct {
	Warnings []responseWarning `json:"warnings,omitempty"`
}

// helpSuggestion provides structured remediation guidance with code examples.
type helpSuggestion struct {
	Title          string `json:"title"`           // e.g., "Arrow operator syntax"
	Explanation    string `json:"explanation"`     // e.g., "Mermaid uses '-->' for connections"
	WrongExample   string `json:"wrong-example"`   // Incorrect code snippet (multiline)
	CorrectExample string `json:"correct-example"` // Correct code snippet (multiline)
	DocLink        string `json:"doc-link"`        // URL fragment (e.g., "#arrow-syntax")
	FixAction      string `json:"fix-action"`      // Brief action to take
}

type responseHintAppliesTo struct {
	Line        int               `json:"line,omitempty"`
	Column      int               `json:"column,omitempty"`
	DiagramType model.DiagramType `json:"diagram-type,omitempty"`
}

// responseHint provides structured, machine-readable syntax remediation hints.
type responseHint struct {
	Code       string                 `json:"code"`
	Message    string                 `json:"message"`
	Severity   string                 `json:"severity"`
	Confidence float64                `json:"confidence"`
	AppliesTo  *responseHintAppliesTo `json:"applies-to,omitempty"`
	FixExample string                 `json:"fix-example,omitempty"`
}

func hintForUnsupportedDiagramType(diagramType model.DiagramType) responseHint {
	return responseHint{
		Code:       "unsupported_diagram_type",
		Message:    "diagram parsed successfully but linting is not available for this Mermaid type yet",
		Severity:   "info",
		Confidence: 1.0,
		AppliesTo: &responseHintAppliesTo{
			DiagramType: diagramType,
		},
		FixExample: "Use a lint-supported Mermaid type (for example: flowchart, classDiagram, or stateDiagram-v2) when lint checks are required.",
	}
}

func hintsForConfigValidationError(validErr *validationError) []responseHint {
	if validErr == nil {
		return nil
	}

	switch validErr.Code {
	case "invalid_option":
		return []responseHint{{
			Code:       "config_invalid_option_value",
			Message:    "configuration contains an invalid option value",
			Severity:   "error",
			Confidence: 1.0,
			FixExample: "Update the value at error.details.path to a documented type/range; for example, set \"limit\": 3 and \"severity\": \"warning\".",
		}}
	case "unknown_option":
		return []responseHint{{
			Code:       "config_unknown_option",
			Message:    "configuration contains an unknown option key",
			Severity:   "error",
			Confidence: 1.0,
			FixExample: "Remove the unknown key at error.details.path and use one of error.details.supported option names.",
		}}
	case "unknown_rule":
		return []responseHint{{
			Code:       "config_unknown_rule",
			Message:    "configuration contains an unknown rule ID",
			Severity:   "error",
			Confidence: 1.0,
			FixExample: "Use one of the supported rule names listed in error.details.supported. See docs/examples/rule-suppressions.md for rule reference.",
		}}
	case "invalid_suppression_selector":
		return []responseHint{{
			Code:       "config_invalid_suppression_selector",
			Message:    "configuration contains an invalid suppression selector format",
			Severity:   "error",
			Confidence: 1.0,
			FixExample: "Correct the selector to one of the valid formats shown in error.details.hint. Example: node:MyNodeID or rule:max-fanout.",
		}}
	case "unsupported_schema_version":
		return []responseHint{{
			Code:       "config_unsupported_schema_version",
			Message:    "configuration schema-version is not supported",
			Severity:   "error",
			Confidence: 1.0,
			FixExample: "Set \"schema-version\" to a value listed in error.details.supported (for example, \"v1\").",
		}}
	case "deprecated_config_format":
		return []responseHint{{
			Code:       "config_deprecated_format",
			Message:    "configuration uses a deprecated format",
			Severity:   "warning",
			Confidence: 1.0,
			FixExample: "Migrate to the versioned shape: {\"schema-version\":\"v1\",\"rules\":{...}}.",
		}}
	default:
		return nil
	}
}

type analyzeResponse struct {
	Valid          bool                 `json:"valid"`
	DiagramType    model.DiagramType    `json:"diagram-type,omitempty"`
	LintSupported  bool                 `json:"lint-supported"`
	RequestID      string               `json:"request-id,omitempty"`
	Timestamp      int64                `json:"timestamp,omitempty"`
	SyntaxError    *syntaxErrorResponse `json:"syntax-error"`
	Issues         []model.Issue        `json:"issues"`
	Hints          []responseHint       `json:"hints,omitempty"`
	Suggestions    []string             `json:"suggestions,omitempty"` // Deprecated: use hints.
	HelpSuggestion *helpSuggestion      `json:"help-suggestion,omitempty"`
	Warnings       []string             `json:"warnings,omitempty"`
	Meta           *responseMeta        `json:"meta,omitempty"`
	Error          *apiErrorDetails     `json:"error,omitempty"`
	Metrics        *metricsResponse     `json:"metrics"`
}

// ruleOptionResponse describes a configurable option for a lint rule.
type ruleOptionResponse struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Description string `json:"description"`
	Constraints string `json:"constraints,omitempty"`
}

// ruleResponse describes built-in rule metadata exposed by GET /rules.
type ruleResponse struct {
	ID                  string                 `json:"id"`
	State               string                 `json:"state"`
	Availability        string                 `json:"availability,omitempty"`
	Severity            string                 `json:"severity"`
	Description         string                 `json:"description"`
	DefaultConfig       map[string]interface{} `json:"default-config"`
	ConfigurableOptions []ruleOptionResponse   `json:"configurable-options"`
	DiagramExamples     []string               `json:"diagram-examples,omitempty"`
}

type diagramTypesResponse struct {
	ParserRecognized []model.DiagramType   `json:"parser-recognized"`
	LintSupported    []model.DiagramFamily `json:"lint-supported"`
}

// apiErrorDetails holds machine-readable and human-readable error information.
type apiErrorDetails struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

// Handler holds the dependencies needed to serve HTTP requests.
type Handler struct {
	parser             ParserInterface
	engine             *engine.Engine
	logger             Logger
	serviceVersion     string
	buildCommit        string
	buildTime          string
	metricsHandler     http.Handler
	telemetryMetrics   *telemetry.Metrics
	analysisCache      *analysisResultCache
	analyzeCounters    analyzeOutcomeCounters
	startTime          time.Time
	mu                 sync.RWMutex
	strictConfigSchema bool
	// parserConcurrency is initialized once in NewHandler and intentionally never
	// replaced, so all requests share one stable limiter instance.
	parserConcurrency *parserConcurrencyLimiter
}

type parserConcurrencyLimiter struct {
	mu       sync.Mutex
	limit    int
	inFlight int
}

func newParserConcurrencyLimiter() *parserConcurrencyLimiter {
	return &parserConcurrencyLimiter{}
}

func (l *parserConcurrencyLimiter) SetLimit(limit int) {
	if limit < 0 {
		limit = 0
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	l.limit = limit
}

func (l *parserConcurrencyLimiter) TryAcquire() bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.limit > 0 && l.inFlight >= l.limit {
		return false
	}

	l.inFlight++
	return true
}

func (l *parserConcurrencyLimiter) Release() {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.inFlight == 0 {
		return
	}

	l.inFlight--
}

type analyzeOutcomeCounters struct {
	validSuccess        atomic.Uint64
	syntaxError         atomic.Uint64
	other               atomic.Uint64
	parserTimeout       atomic.Uint64
	parserSubprocess    atomic.Uint64
	parserDecode        atomic.Uint64
	parserContract      atomic.Uint64
	parserInternalError atomic.Uint64
}

type analyzeOutcomeSnapshot struct {
	validSuccess        uint64
	syntaxError         uint64
	other               uint64
	parserTimeout       uint64
	parserSubprocess    uint64
	parserDecode        uint64
	parserContract      uint64
	parserInternalError uint64
}

func (c *analyzeOutcomeCounters) Snapshot() analyzeOutcomeSnapshot {
	return analyzeOutcomeSnapshot{
		validSuccess:        c.validSuccess.Load(),
		syntaxError:         c.syntaxError.Load(),
		other:               c.other.Load(),
		parserTimeout:       c.parserTimeout.Load(),
		parserSubprocess:    c.parserSubprocess.Load(),
		parserDecode:        c.parserDecode.Load(),
		parserContract:      c.parserContract.Load(),
		parserInternalError: c.parserInternalError.Load(),
	}
}

func (c *analyzeOutcomeCounters) Increment(outcome string) {
	switch outcome {
	case telemetry.OutcomeLintSuccess:
		c.validSuccess.Add(1)
	case telemetry.OutcomeSyntaxError:
		c.syntaxError.Add(1)
	case telemetry.OutcomeParserTimeout:
		c.parserTimeout.Add(1)
	case telemetry.OutcomeParserSubprocessErr:
		c.parserSubprocess.Add(1)
	case telemetry.OutcomeParserDecodeErr:
		c.parserDecode.Add(1)
	case telemetry.OutcomeParserContractErr:
		c.parserContract.Add(1)
	case telemetry.OutcomeInternalError:
		c.parserInternalError.Add(1)
	case telemetry.OutcomeOther:
		c.other.Add(1)
	}
}

type analyzeOutcomeMetricsResponse struct {
	Analyze map[string]uint64 `json:"analyze"`
	Parser  map[string]uint64 `json:"parser"`
}

type requestRuleMetricsSink struct {
	mu     sync.Mutex
	byRule map[string]engine.RuleMetrics
}

func newRequestRuleMetricsSink() *requestRuleMetricsSink {
	return &requestRuleMetricsSink{byRule: make(map[string]engine.RuleMetrics)}
}

func (s *requestRuleMetricsSink) RecordRuleMetrics(metrics engine.RuleMetrics) {
	s.mu.Lock()
	defer s.mu.Unlock()

	aggregated := s.byRule[metrics.RuleID]
	aggregated.RuleID = metrics.RuleID
	aggregated.Executions += metrics.Executions
	aggregated.IssuesEmitted += metrics.IssuesEmitted
	aggregated.TotalDurationNS += metrics.TotalDurationNS
	s.byRule[metrics.RuleID] = aggregated
}

func (s *requestRuleMetricsSink) Snapshot() []engine.RuleMetrics {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]engine.RuleMetrics, 0, len(s.byRule))
	for _, metrics := range s.byRule {
		out = append(out, metrics)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].RuleID < out[j].RuleID
	})
	return out
}

type infoResponse struct {
	ServiceVersion       string                `json:"service-version,omitempty"`
	ParserVersion        string                `json:"parser-version,omitempty"`
	MermaidVersion       string                `json:"mermaid-version,omitempty"`
	ParserTimeoutSeconds int                   `json:"parser-timeout-seconds,omitempty"`
	ParserRecognized     []model.DiagramType   `json:"parser-recognized"`
	LintSupported        []model.DiagramFamily `json:"lint-supported"`
	SupportedRules       []string              `json:"supported-rules"`
	SupportedRuleIDs     []string              `json:"supported-rule-ids"`
}

// healthMetricsResponse provides extended health and metrics information.
type healthMetricsResponse struct {
	Status              string                `json:"status"`
	Timestamp           int64                 `json:"timestamp"`
	Uptime              float64               `json:"uptime-seconds"`
	BuildCommit         string                `json:"build-commit,omitempty"`
	BuildTime           string                `json:"build-time,omitempty"`
	ParserReady         bool                  `json:"parser-ready"`
	ParserVersion       string                `json:"parser-version,omitempty"`
	LintSupported       []model.DiagramFamily `json:"lint-supported"`
	TotalRequests       uint64                `json:"total-requests"`
	SuccessfulAnalyses  healthMetricsOutcome  `json:"successful-analyses"`
	FailedAnalyses      healthMetricsOutcome  `json:"failed-analyses"`
	MedianParserLatency float64               `json:"median-parser-latency-ms"`
	P95ParserLatency    float64               `json:"p95-parser-latency-ms"`
}

// healthMetricsOutcome breaks down analyses by outcome for health endpoint.
type healthMetricsOutcome struct {
	Total          uint64 `json:"total"`
	SyntaxErrors   uint64 `json:"syntax-errors,omitempty"`
	LintSuccess    uint64 `json:"lint-success,omitempty"`
	Other          uint64 `json:"other,omitempty"`
	ParserTimeout  uint64 `json:"parser-timeout,omitempty"`
	ParserErrors   uint64 `json:"parser-errors,omitempty"`
	InternalErrors uint64 `json:"internal-errors,omitempty"`
}

// NewHandler creates a Handler with the given parser and engine.
// This constructor allows dependency injection for testing.
func NewHandler(p ParserInterface, e *engine.Engine) *Handler {
	if p == nil {
		p = noopParser{}
	}

	if e == nil {
		e = engine.New()
	}

	return &Handler{
		parser:             p,
		engine:             e,
		logger:             normalizeLogger(NewLogger("api")),
		startTime:          time.Now(),
		strictConfigSchema: defaultStrictConfigSchema.Load(),
		parserConcurrency:  newParserConcurrencyLimiter(),
		analysisCache:      newAnalysisResultCache(defaultAnalysisCacheEntries, defaultAnalysisCacheTTL, defaultAnalysisCacheBytes, nil),
	}
}

func (h *Handler) ensureEngineAvailable(w http.ResponseWriter, r *http.Request) bool {
	if h.engine != nil {
		return true
	}

	if r != nil {
		writeErrorWithDetailsAndContext(
			w,
			r,
			http.StatusInternalServerError,
			"internal_error",
			"analysis engine unavailable",
			map[string]any{"dependency": "engine"},
		)
		return false
	}

	writeErrorWithDetails(
		w,
		http.StatusInternalServerError,
		"internal_error",
		"analysis engine unavailable",
		map[string]any{"dependency": "engine"},
	)
	return false
}

func writeSARIFEngineUnavailable(w http.ResponseWriter, meta sarif.RequestMetadata) {
	report := sarif.TransformError(sarif.ErrorInfo{
		Code:    "internal_error",
		Message: "analysis engine unavailable",
	}, meta)
	writeSARIF(w, http.StatusInternalServerError, report)
}

// SetStrictConfigSchema toggles strict config schema enforcement for this handler.
// When strict mode is enabled, legacy config formats are rejected.
func (h *Handler) SetStrictConfigSchema(strict bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.strictConfigSchema = strict
}

func (h *Handler) strictConfigSchemaEnabled() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.strictConfigSchema
}

// SetParserConcurrencyLimit configures a limit for concurrent parser invocations.
// A value <= 0 disables the limit.
func (h *Handler) SetParserConcurrencyLimit(limit int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.parserConcurrency.SetLimit(limit)
}

func (h *Handler) tryAcquireParserSlot() (func(), bool) {
	if !h.parserConcurrency.TryAcquire() {
		return nil, false
	}

	var releaseOnce sync.Once
	return func() {
		releaseOnce.Do(h.parserConcurrency.Release)
	}, true
}

// SetMetricsHandler configures the exporter used by GET /metrics.
func (h *Handler) SetMetricsHandler(metricsHandler http.Handler) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.metricsHandler = metricsHandler
}

// SetTelemetryMetrics configures application telemetry collectors.
func (h *Handler) SetTelemetryMetrics(metrics *telemetry.Metrics) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.telemetryMetrics = metrics
	if setter, ok := h.parser.(ParserCacheMetricsSetter); ok {
		setter.SetCacheMetrics(metrics)
	}
}

// SetServiceVersion configures a service/app version for informational endpoints.
func (h *Handler) SetServiceVersion(version string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.serviceVersion = strings.TrimSpace(version)
}

// SetBuildMetadata configures build metadata for informational endpoints.
func (h *Handler) SetBuildMetadata(commit string, buildTime string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.buildCommit = strings.TrimSpace(commit)
	h.buildTime = strings.TrimSpace(buildTime)
}

// SetLogger configures structured logging for API handlers.
func (h *Handler) SetLogger(logger Logger) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.logger = normalizeLogger(logger)
}

// NewHandlerWithScript creates a Handler wired with a real parser using the given script path.
// This is the typical constructor for production use.
func NewHandlerWithScript(scriptPath string) (*Handler, error) {
	p, err := parser.New(scriptPath)
	if err != nil {
		return nil, err
	}

	return NewHandler(
		p,
		engine.New(),
	), nil
}

// SetStrictConfigSchema sets the default strict config schema enforcement for newly
// constructed handlers.
// Deprecated: prefer per-handler configuration via (*Handler).SetStrictConfigSchema.
func SetStrictConfigSchema(strict bool) {
	defaultStrictConfigSchema.Store(strict)
}

// SetStrictConfigSchemaForTesting is a deprecated alias for SetStrictConfigSchema.
func SetStrictConfigSchemaForTesting(strict bool) {
	SetStrictConfigSchema(strict)
}

// RegisterRoutes attaches all routes to mux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	// Canonical versioned API routes.
	mux.HandleFunc("GET /v1/healthz", h.Healthz)
	mux.HandleFunc("GET /v1/health", h.Healthz)
	mux.HandleFunc("GET /v1/health/metrics", h.HealthMetrics)
	mux.HandleFunc("GET /v1/ready", h.Ready)
	mux.HandleFunc("GET /v1/info", h.Info)
	mux.HandleFunc("GET /v1/metrics", h.Metrics)
	mux.HandleFunc("GET /v1/internal/metrics", h.InternalMetrics)
	mux.HandleFunc("GET /v1/rules", h.ListRules)
	mux.HandleFunc("GET /v1/rules/schema", h.RuleConfigSchema)
	mux.HandleFunc("GET /v1/diagram-types", h.DiagramTypes)
	mux.HandleFunc("GET /v1/analyze/help", h.AnalyzeHelp)
	mux.HandleFunc("POST /v1/analyze", h.Analyze)
	mux.HandleFunc("POST /v1/analyse", h.Analyze)
	mux.HandleFunc("POST /v1/analyze/raw", h.AnalyzeRaw)
	mux.HandleFunc("POST /v1/analyse/raw", h.AnalyzeRaw)
	mux.HandleFunc("POST /v1/analyze/sarif", h.AnalyzeSARIF)
	mux.HandleFunc("GET /v1/spec", h.ServeSpec)
	mux.HandleFunc("GET /v1/docs", h.ServeSwagger)
	mux.HandleFunc("GET /v1/docs/swagger-tester.js", h.ServeSwaggerTesterJS)
	mux.HandleFunc("GET /v1/benchmark.html", h.ServeBenchmark)
	mux.HandleFunc("GET /v1/config-versions", h.ConfigVersions)
	mux.HandleFunc("GET /v1/version", h.Version)

	// Legacy unversioned routes were removed in v1.0.1+.
	// All clients must use /v1/* endpoints.
	// See docs/migration-guide.md for migration steps.
}

// InternalMetrics handles GET /internal/metrics and returns analyze outcome counters.
func (h *Handler) InternalMetrics(w http.ResponseWriter, _ *http.Request) {
	snapshot := h.analyzeCounters.Snapshot()

	writeJSON(w, http.StatusOK, analyzeOutcomeMetricsResponse{
		Analyze: map[string]uint64{
			"valid_success": snapshot.validSuccess,
			"syntax_error":  snapshot.syntaxError,
			"other":         snapshot.other,
		},
		Parser: map[string]uint64{
			"timeout":    snapshot.parserTimeout,
			"subprocess": snapshot.parserSubprocess,
			"decode":     snapshot.parserDecode,
			"contract":   snapshot.parserContract,
			"internal":   snapshot.parserInternalError,
			"other":      snapshot.other,
		},
	})
}

func (h *Handler) incrementAnalyzeOutcomeCounter(outcome string) {
	h.analyzeCounters.Increment(outcome)
}

// Metrics handles GET /metrics and serves exporter output when configured.
func (h *Handler) Metrics(w http.ResponseWriter, r *http.Request) {
	h.mu.RLock()
	metricsHandler := h.metricsHandler
	h.mu.RUnlock()

	if metricsHandler == nil {
		writeError(w, http.StatusNotImplemented, "metrics_not_configured", "metrics exporter is not configured")
		return
	}

	metricsHandler.ServeHTTP(w, r)
}

func getRuleExamples(ruleID string) []string {
	// Return example diagrams that trigger violations for each rule.
	examples := map[string][]string{
		"no-duplicate-node-ids": {
			"graph TD\n  A[Node A]\n  B[Another Node]\n  A[Duplicate ID]\n  A --> B",
		},
		"no-disconnected-nodes": {
			"graph TD\n  A[Connected] --> B[Also Connected]\n  C[Lonely Node]\n  D[Orphaned]",
		},
		"max-fanout": {
			"graph TD\n  Root[Hub]\n  Root --> A[Branch 1]\n  Root --> B[Branch 2]\n  Root --> C[Branch 3]\n  Root --> D[Branch 4]\n  Root --> E[Branch 5]",
		},
		"max-depth": {
			"graph TD\n  A[Level 1] --> B[Level 2]\n  B --> C[Level 3]\n  C --> D[Level 4]\n  D --> E[Level 5]\n  E --> F[Level 6]",
		},
		"no-cycles": {
			"graph TD\n  A[Start] --> B[Middle]\n  B --> C[End]\n  C --> A",
		},
	}

	if diagrams, exists := examples[ruleID]; exists {
		return diagrams
	}
	return []string{}
}

// ListRules handles GET /rules.
func (h *Handler) ListRules(w http.ResponseWriter, _ *http.Request) {
	metadata := rules.ListRuleMetadata()
	resp := make([]ruleResponse, 0, len(metadata))
	for _, rule := range metadata {
		options := make([]ruleOptionResponse, 0, len(rule.ConfigurableOptions))
		for _, option := range rule.ConfigurableOptions {
			options = append(options, ruleOptionResponse{
				Name:        option.Name,
				Type:        option.Type,
				Description: option.Description,
				Constraints: option.Constraints,
			})
		}
		resp = append(resp, ruleResponse{
			ID:                  rule.ID,
			State:               rule.State,
			Availability:        rule.Availability,
			Severity:            rule.Severity,
			Description:         rule.Description,
			DefaultConfig:       rule.DefaultConfig,
			ConfigurableOptions: options,
			DiagramExamples:     getRuleExamples(rule.ID),
		})
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"rules": resp})
}

// RuleConfigSchema handles GET /rules/schema.
func (h *Handler) RuleConfigSchema(w http.ResponseWriter, r *http.Request) {
	if !h.ensureEngineAvailable(w, r) {
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"schema": rules.ConfigJSONSchemaForRuleIDs(h.engine.KnownRuleIDs())})
}

// DiagramTypes handles GET /diagram-types.
func (h *Handler) DiagramTypes(w http.ResponseWriter, _ *http.Request) {
	families := h.lintSupportedFamilies()
	writeJSON(w, http.StatusOK, diagramTypesResponse{
		ParserRecognized: model.RecognizedDiagramTypes(),
		LintSupported:    families,
	})
}

func (h *Handler) lintSupportedFamilies() []model.DiagramFamily {
	if h.engine == nil {
		return []model.DiagramFamily{}
	}
	return h.engine.DiagramFamilies()
}

func (h *Handler) isLintSupported(family model.DiagramFamily) bool {
	for _, f := range h.lintSupportedFamilies() {
		if f == family {
			return true
		}
	}
	return false
}

// Healthz handles GET /healthz and reports process liveness.
func (h *Handler) Healthz(w http.ResponseWriter, _ *http.Request) {
	h.mu.RLock()
	buildCommit := h.buildCommit
	buildTime := h.buildTime
	h.mu.RUnlock()

	resp := map[string]string{"status": "ok"}
	if buildCommit != "" {
		resp["build-commit"] = buildCommit
	}
	if buildTime != "" {
		resp["build-time"] = buildTime
	}
	writeJSON(w, http.StatusOK, resp)
}

// Ready handles GET /ready and reports dependency readiness.
func (h *Handler) Ready(w http.ResponseWriter, _ *http.Request) {
	if checker, ok := h.parser.(ReadinessChecker); ok {
		if err := checker.Ready(); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"status": "not_ready",
				"error": &apiErrorDetails{
					Code:    "not_ready",
					Message: err.Error(),
				},
			})
			return
		}
	}

	h.mu.RLock()
	buildCommit := h.buildCommit
	buildTime := h.buildTime
	h.mu.RUnlock()

	resp := map[string]string{"status": "ready"}
	if buildCommit != "" {
		resp["build-commit"] = buildCommit
	}
	if buildTime != "" {
		resp["build-time"] = buildTime
	}
	if provider, ok := h.parser.(VersionInfoProvider); ok {
		if info, err := provider.VersionInfo(); err == nil {
			resp["parser-version"] = info.ParserVersion
			resp["mermaid-version"] = info.MermaidVersion
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// HealthMetrics handles GET /v1/health/metrics and returns extended health status with metrics.
func (h *Handler) HealthMetrics(w http.ResponseWriter, _ *http.Request) {
	h.mu.RLock()
	buildCommit := h.buildCommit
	buildTime := h.buildTime
	startTime := h.startTime
	h.mu.RUnlock()

	uptime := time.Since(startTime).Seconds()

	// Check parser readiness
	parserReady := true
	parserVersion := ""
	if checker, ok := h.parser.(ReadinessChecker); ok {
		if err := checker.Ready(); err != nil {
			parserReady = false
		}
	}
	if provider, ok := h.parser.(VersionInfoProvider); ok {
		if info, err := provider.VersionInfo(); err == nil {
			parserVersion = info.ParserVersion
		}
	}

	// Get lint-supported diagram families
	lintSupported := []model.DiagramFamily{}
	if h.engine != nil {
		lintSupported = h.engine.DiagramFamilies()
	}

	// Aggregate analyze outcome counters
	snapshot := h.analyzeCounters.Snapshot()
	validSuccess := snapshot.validSuccess
	syntaxError := snapshot.syntaxError
	other := snapshot.other
	parserTimeout := snapshot.parserTimeout
	parserSubprocess := snapshot.parserSubprocess
	parserDecode := snapshot.parserDecode
	parserContract := snapshot.parserContract
	parserInternalError := snapshot.parserInternalError

	totalRequests := validSuccess +
		syntaxError +
		other +
		parserTimeout +
		parserSubprocess +
		parserDecode +
		parserContract +
		parserInternalError

	successfulAnalyses := healthMetricsOutcome{
		Total:       validSuccess,
		LintSuccess: validSuccess,
	}
	failedTotal := syntaxError + other + parserTimeout + parserSubprocess + parserDecode + parserContract + parserInternalError

	failedAnalyses := healthMetricsOutcome{
		Total:          failedTotal,
		SyntaxErrors:   syntaxError,
		Other:          other,
		ParserTimeout:  parserTimeout,
		ParserErrors:   parserSubprocess + parserDecode + parserContract,
		InternalErrors: parserInternalError,
	}

	// TODO: Add real P50/P95 latency data when histogram metrics are collected
	resp := healthMetricsResponse{
		Status:              "ok",
		Timestamp:           time.Now().UnixMilli(),
		Uptime:              uptime,
		BuildCommit:         buildCommit,
		BuildTime:           buildTime,
		ParserReady:         parserReady,
		ParserVersion:       parserVersion,
		LintSupported:       lintSupported,
		TotalRequests:       totalRequests,
		SuccessfulAnalyses:  successfulAnalyses,
		FailedAnalyses:      failedAnalyses,
		MedianParserLatency: 0, // TODO: populate from histogram
		P95ParserLatency:    0, // TODO: populate from histogram
	}
	writeJSON(w, http.StatusOK, resp)
}

// Info handles GET /info and returns service/parser capability metadata.
func (h *Handler) Info(w http.ResponseWriter, _ *http.Request) {
	h.mu.RLock()
	serviceVersion := h.serviceVersion
	h.mu.RUnlock()

	resp := infoResponse{
		ServiceVersion:   serviceVersion,
		ParserRecognized: model.RecognizedDiagramTypes(),
		LintSupported:    h.lintSupportedFamilies(),
		SupportedRules:   supportedRuleIDs(),
		SupportedRuleIDs: h.supportedRuleIDs(),
	}
	if provider, ok := h.parser.(VersionInfoProvider); ok {
		if info, err := provider.VersionInfo(); err == nil {
			resp.ParserVersion = info.ParserVersion
			resp.MermaidVersion = info.MermaidVersion
		}
	}
	// Retrieve parser timeout if available
	if timeoutProvider, ok := h.parser.(TimeoutProvider); ok {
		resp.ParserTimeoutSeconds = int(timeoutProvider.Timeout().Seconds())
	}

	writeJSON(w, http.StatusOK, resp)
}

func supportedRuleIDs() []string {
	metadata := rules.ListRuleMetadata()
	ruleIDs := make([]string, 0, len(metadata))
	for _, rule := range metadata {
		if rule.State != "implemented" {
			continue
		}
		ruleIDs = append(ruleIDs, rule.ID)
	}
	return ruleIDs
}

func (h *Handler) supportedRuleIDs() []string {
	if h.engine == nil {
		return []string{}
	}

	known := h.engine.KnownRuleIDs()
	ruleIDs := make([]string, 0, len(known))
	for ruleID := range known {
		ruleIDs = append(ruleIDs, ruleID)
	}
	sort.Strings(ruleIDs)
	return ruleIDs
}

// Version handles GET /version and returns app/build version metadata.
func (h *Handler) Version(w http.ResponseWriter, _ *http.Request) {
	h.mu.RLock()
	serviceVersion := h.serviceVersion
	buildCommit := h.buildCommit
	buildTime := h.buildTime
	h.mu.RUnlock()

	resp := map[string]string{}
	if serviceVersion != "" {
		resp["version"] = serviceVersion
	}
	if buildCommit != "" {
		resp["build-commit"] = buildCommit
	}
	if buildTime != "" {
		resp["build-time"] = buildTime
	}
	if provider, ok := h.parser.(VersionInfoProvider); ok {
		if info, err := provider.VersionInfo(); err == nil {
			if info.ParserVersion != "" {
				resp["parser-version"] = info.ParserVersion
			}
			if info.MermaidVersion != "" {
				resp["mermaid-version"] = info.MermaidVersion
			}
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

// ConfigVersions handles GET /v1/config-versions and returns config schema version compatibility info.
func (h *Handler) ConfigVersions(w http.ResponseWriter, _ *http.Request) {
	resp := map[string]interface{}{
		"current":   rules.CurrentConfigSchemaVersion,
		"supported": []string{rules.CurrentConfigSchemaVersion},
		"deprecations": []map[string]interface{}{
			{
				"version":         "unversioned",
				"status":          "deprecated",
				"sunset-date":     "2026-12-31T23:59:59Z",
				"replacement":     "Use config.schema-version: v1 with config.rules structure",
				"migration-notes": "Legacy flat config shapes and unversioned config structures must be migrated to the v1 schema.",
			},
			{
				"version":         "schema_version (underscore)",
				"status":          "deprecated",
				"sunset-date":     "2026-09-30T23:59:59Z",
				"replacement":     "Use config.schema-version (hyphenated) instead",
				"migration-notes": "The underscore variant config.schema_version is deprecated; migrate to config.schema-version.",
			},
		},
		"compatibility": map[string]interface{}{
			"api-version":            "1.0",
			"accepts-accept-version": true,
			"version-negotiation":    "Use Accept-Version header to request specific API versions. Response includes Content-Version header.",
			"rate-limiting":          "Rate limit info available in X-RateLimit-* response headers.",
		},
	}
	writeJSON(w, http.StatusOK, resp)
}

// AnalyzeHelp handles GET /analyze/help and returns diagram templates and common error guidance.
func (h *Handler) AnalyzeHelp(w http.ResponseWriter, r *http.Request) {
	helpResponse := map[string]any{
		"diagram-types": map[string]map[string]string{
			"flowchart": {
				"description": "Directed acyclic graph for processes, workflows, and decision trees",
				"example":     "flowchart TD\n    Start([Start]) --> Process[Do Something]\n    Process --> End([End])",
			},
			"sequence": {
				"description": "Interactions between participants over time",
				"example":     "sequenceDiagram\n    Alice->>Bob: Hello!\n    Bob-->>Alice: Hi there!",
			},
			"class": {
				"description": "Object-oriented class hierarchy and relationships",
				"example":     "classDiagram\n    class Animal {\n        +String name\n        +eat()\n    }",
			},
			"er": {
				"description": "Entity-relationship diagrams for data models",
				"example":     "erDiagram\n    CUSTOMER ||--o{ ORDER : places\n    ORDER ||--|{ ITEM : contains",
			},
			"state": {
				"description": "State machines and workflows with state transitions",
				"example":     "stateDiagram-v2\n    [*] --> Active\n    Active --> Inactive\n    Inactive --> [*]",
			},
		},
		"common-errors": []map[string]string{
			{
				"pattern": "No diagram type detected",
				"fix":     "Start your diagram with a type keyword: flowchart, sequenceDiagram, classDiagram, erDiagram, or stateDiagram-v2",
				"example": "flowchart TD\n  A[Start] --> B[End]",
			},
			{
				"pattern": "Looks like Graphviz syntax",
				"fix":     "Use Mermaid syntax instead. Replace 'digraph' with 'flowchart TD' and '->' with '-->'",
				"example": "flowchart TD\n  A --> B",
			},
			{
				"pattern": "Unexpected token",
				"fix":     "Check syntax: correct arrow operators, bracket matching, and indentation (use spaces, not tabs)",
				"example": "flowchart TD\n  A[Valid Label] --> B[Another]",
			},
			{
				"pattern": "Tab indentation detected",
				"fix":     "Replace tabs with spaces (2-4 spaces per indentation level)",
				"example": "flowchart TD\n    A --> B",
			},
		},
		"arrow-syntax": map[string]string{
			"flowchart": "-->, -..-, -.->, or ===",
			"sequence":  "->, -->, ->>, ->>",
			"class":     "<|--, *--, o--",
			"er":        "||, |o, o|, ||",
		},
		"resources": map[string]string{
			"documentation": "https://mermaid.js.org/intro/",
			"syntax-guide":  "https://mermaid.js.org/syntax/flowchart.html",
		},
	}

	writeJSON(w, http.StatusOK, helpResponse)
}

// Analyze handles POST /analyze.
func (h *Handler) Analyze(w http.ResponseWriter, r *http.Request) {
	emitAnalyseAliasWarning(w, r)
	h.analyzeWithCallback(w, r, func(resp analyzeResponse) {
		writeJSON(w, http.StatusOK, resp)
	})
}

func (h *Handler) analyzeWithCallback(w http.ResponseWriter, r *http.Request, onValid func(resp analyzeResponse)) {
	observeAnalyzeOutcome := func(outcome string) {
		canonicalOutcome := telemetry.CanonicalOutcome(outcome)
		h.mu.RLock()
		metrics := h.telemetryMetrics
		h.mu.RUnlock()
		if metrics != nil {
			metrics.ObserveAnalyzeOutcome(canonicalOutcome)
		}
		h.incrementAnalyzeOutcomeCounter(canonicalOutcome)
	}

	h.mu.RLock()
	logger := normalizeLogger(h.logger)
	h.mu.RUnlock()

	r.Body = http.MaxBytesReader(w, r.Body, maxAnalyzeBodyBytes)

	var req analyzeRequest
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&req); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			observeAnalyzeOutcome("request_too_large")
			writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds 1 MiB limit")
			return
		}
		observeAnalyzeOutcome("invalid_json")
		writeError(w, http.StatusBadRequest, "invalid_json", "invalid JSON body")
		return
	}
	var trailingPayload struct{}
	if err := decoder.Decode(&trailingPayload); err != io.EOF {
		observeAnalyzeOutcome("invalid_json")
		writeError(w, http.StatusBadRequest, "invalid_json", "invalid JSON body")
		return
	}
	if req.Code == "" {
		observeAnalyzeOutcome("missing_code")
		writeError(w, http.StatusBadRequest, "missing_code", "field 'code' is required")
		return
	}

	if !h.ensureEngineAvailable(w, r) {
		observeAnalyzeOutcome(telemetry.OutcomeInternalError)
		return
	}

	lenientMode := extractAllowUnknownRulesFlag(req.Config)
	cfg, deprecationWarnings, configValidationErr := parseConfig(req.Config, h.engine.KnownRuleIDs(), h.strictConfigSchemaEnabled(), lenientMode)
	if configValidationErr != nil {
		observeAnalyzeOutcome(configValidationErr.Code)
		writeConfigValidationError(w, configValidationErr)
		return
	}

	deprecationWarnings = uniqueStrings(deprecationWarnings)
	emitLegacyConfigWarnings(r.Context(), logger, w, deprecationWarnings)

	normalizedCfg, err := h.engine.NormalizeConfig(cfg)
	if err != nil {
		observeAnalyzeOutcome("invalid_config")
		writeError(w, http.StatusBadRequest, "invalid_config", err.Error())
		return
	}

	releaseParserSlot, ok := h.tryAcquireParserSlot()
	if !ok {
		observeAnalyzeOutcome("server_busy")
		setServerBusyRetryAfterHeader(w)
		writeErrorWithDetailsAndContext(w, r, http.StatusServiceUnavailable, "server_busy", "parser concurrency limit reached; try again", nil)
		return
	}
	defer releaseParserSlot()

	parseStart := time.Now()
	diagram, syntaxErr, err := h.parseWithRequestSettings(req, normalizedCfg)
	parseDuration := time.Since(parseStart)
	if err != nil {
		if errors.Is(err, errInvalidRequest) {
			observeAnalyzeOutcome("invalid_option")
			writeErrorWithDetailsAndContext(w, r, http.StatusBadRequest, "invalid_option", strings.TrimPrefix(err.Error(), errInvalidRequest.Error()+": "), nil)
			return
		}
		outcome := parserFailureOutcome(err)
		h.mu.RLock()
		metrics := h.telemetryMetrics
		h.mu.RUnlock()
		if metrics != nil {
			metrics.ObserveParserDuration(outcome, parseDuration)
			metrics.ObserveParserLatency(outcome, parseDuration)
		}
		observeAnalyzeOutcome(outcome)
		setAnalyzeLogFields(r.Context(), "", outcome, string(model.DiagramTypeUnknown))
		logger.Error("parser failure", "request_id", RequestIDFromContext(r.Context()), "route", r.URL.Path, "method", r.Method, "parser_outcome", outcome, "error", err.Error())
		writeParserFailure(w, r.Context(), logger, err)
		return
	}

	if syntaxErr != nil {
		h.mu.RLock()
		metrics := h.telemetryMetrics
		h.mu.RUnlock()
		if metrics != nil {
			metrics.ObserveParserDuration(telemetry.OutcomeSyntaxError, parseDuration)
			metrics.ObserveParserLatency(telemetry.OutcomeSyntaxError, parseDuration)
		}
		observeAnalyzeOutcome(telemetry.OutcomeSyntaxError)
		diagramType := defaultDiagramTypeForSyntaxError(req.Code)
		setAnalyzeLogFields(r.Context(), "", telemetry.OutcomeSyntaxError, string(diagramType))
		hints := hintsForSyntaxError(syntaxErr, req.Code)
		suggestions := suggestionsFromHints(hints)
		helpSugg := helpForSyntaxError(syntaxErr, req.Code)
		// On syntax errors, lint-supported is always false because the diagram cannot be linted
		resp := analyzeResponse{
			Valid:          false,
			DiagramType:    diagramType,
			LintSupported:  false,
			RequestID:      RequestIDFromContext(r.Context()),
			Timestamp:      time.Now().UnixMilli(),
			Hints:          hints,
			Suggestions:    suggestions,
			HelpSuggestion: helpSugg,
			Warnings:       deprecationWarnings,
			Meta:           responseMetaForWarnings(deprecationWarnings),
			SyntaxError: &syntaxErrorResponse{
				Message: syntaxErr.Message,
				Line:    syntaxErr.Line,
				Column:  syntaxErr.Column,
			},
			Issues:  []model.Issue{},
			Metrics: defaultMetrics(diagramType),
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	if diagram == nil {
		h.mu.RLock()
		metrics := h.telemetryMetrics
		h.mu.RUnlock()
		if metrics != nil {
			metrics.ObserveParserDuration(telemetry.OutcomeInternalError, parseDuration)
			metrics.ObserveParserLatency(telemetry.OutcomeInternalError, parseDuration)
		}
		observeAnalyzeOutcome(telemetry.OutcomeInternalError)
		setAnalyzeLogFields(r.Context(), "", telemetry.OutcomeInternalError, string(model.DiagramTypeUnknown))
		logger.Error("parser returned nil diagram", "request_id", RequestIDFromContext(r.Context()), "route", r.URL.Path, "method", r.Method)
		writeError(w, http.StatusInternalServerError, "internal_error", "parser returned nil diagram")
		return
	}

	h.mu.RLock()
	metrics := h.telemetryMetrics
	h.mu.RUnlock()
	if metrics != nil {
		metrics.ObserveParserDuration(telemetry.OutcomeLintSuccess, parseDuration)
		metrics.ObserveParserLatency(telemetry.OutcomeLintSuccess, parseDuration)
	}

	family := diagram.Type.Family()
	if !h.isLintSupported(family) {
		observeAnalyzeOutcome("unsupported_diagram_type")
		setAnalyzeLogFields(r.Context(), "", "unsupported_diagram_type", string(diagram.Type))
		// Linting is not supported for this diagram type, return zero metrics.
		unsupportedIssue := model.Issue{
			RuleID:   "unsupported-diagram-type",
			Severity: "info",
			Message:  "diagram type \"" + string(diagram.Type) + "\" is parsed but lint rules are not available yet",
		}
		resp := analyzeResponse{
			Valid:         true,
			DiagramType:   diagram.Type,
			LintSupported: false,
			RequestID:     RequestIDFromContext(r.Context()),
			Timestamp:     time.Now().UnixMilli(),
			SyntaxError:   nil,
			Issues:        []model.Issue{unsupportedIssue},
			Warnings:      deprecationWarnings,
			Meta:          responseMetaForWarnings(deprecationWarnings),
			Hints:         []responseHint{hintForUnsupportedDiagramType(diagram.Type)},
			Error: &apiErrorDetails{
				Code:    "unsupported_diagram_type",
				Message: "diagram type is parsed but linting is not supported",
			},
			Metrics: zeroMetrics(diagram.Type),
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	cacheKey := analysisResultCacheKey(diagram, normalizedCfg)
	core, cacheHit, cacheEvictions := h.analysisCache.Get(cacheKey)
	h.mu.RLock()
	metrics = h.telemetryMetrics
	h.mu.RUnlock()
	if metrics != nil {
		if cacheHit {
			metrics.ObserveAnalysisCacheEvent("hit")
		} else {
			metrics.ObserveAnalysisCacheEvent("miss")
		}
		for i := 0; i < cacheEvictions; i++ {
			metrics.ObserveAnalysisCacheEvent("eviction")
		}
	}
	if !cacheHit {
		ruleMetricsSink := newRequestRuleMetricsSink()
		core.Issues = h.engine.RunWithInstrumentation(diagram, normalizedCfg, ruleMetricsSink)
		core.Metrics = computeMetrics(diagram, core.Issues)
		for _, ruleMetrics := range ruleMetricsSink.Snapshot() {
			logger.Info(
				"engine rule metrics",
				"request_id", RequestIDFromContext(r.Context()),
				"rule_id", ruleMetrics.RuleID,
				"executions", ruleMetrics.Executions,
				"issues_emitted", ruleMetrics.IssuesEmitted,
				"total_duration_ns", ruleMetrics.TotalDurationNS,
			)
			h.mu.RLock()
			metrics = h.telemetryMetrics
			h.mu.RUnlock()
			if metrics != nil {
				metrics.RecordRuleMetrics(ruleMetrics)
			}
		}
		if h.analysisCache != nil {
			for i := 0; i < h.analysisCache.Set(cacheKey, core); i++ {
				h.mu.RLock()
				metrics = h.telemetryMetrics
				h.mu.RUnlock()
				if metrics != nil {
					metrics.ObserveAnalysisCacheEvent("eviction")
				}
			}
		}
	}
	observeAnalyzeOutcome(telemetry.OutcomeLintSuccess)
	setAnalyzeLogFields(r.Context(), "", telemetry.OutcomeLintSuccess, string(diagram.Type))

	resp := analyzeResponse{
		Valid:         true,
		DiagramType:   diagram.Type,
		LintSupported: h.isLintSupported(diagram.Type.Family()),
		RequestID:     RequestIDFromContext(r.Context()),
		Timestamp:     time.Now().UnixMilli(),
		SyntaxError:   nil,
		Issues:        core.Issues,
		Warnings:      deprecationWarnings,
		Meta:          responseMetaForWarnings(deprecationWarnings),
		Metrics:       core.Metrics,
	}
	onValid(resp)
}

// AnalyzeRaw handles POST /analyze/raw.
// Accepts raw mermaid code (plain text) directly in the request body.
// Auto-detects format: tries JSON with "code" field first, falls back to treating body as raw mermaid.
// JSON requests can also include config and parser settings, matching /analyze behavior.
func (h *Handler) AnalyzeRaw(w http.ResponseWriter, r *http.Request) {
	emitAnalyseAliasWarning(w, r)
	h.analyzeRawWithCallback(w, r, func(resp analyzeResponse) {
		writeJSON(w, http.StatusOK, resp)
	})
}

func emitAnalyseAliasWarning(w http.ResponseWriter, r *http.Request) {
	if r == nil || r.URL == nil {
		return
	}

	switch r.URL.Path {
	case "/v1/analyse":
		w.Header().Set("Deprecation", "true")
		w.Header().Add("Warning", v1AnalyseDeprecationWarning)
	case "/v1/analyse/raw":
		w.Header().Set("Deprecation", "true")
		w.Header().Add("Warning", v1AnalyseRawDeprecationWarning)
	}
}

func (h *Handler) analyzeRawWithCallback(w http.ResponseWriter, r *http.Request, onValid func(resp analyzeResponse)) {
	observeAnalyzeOutcome := func(outcome string) {
		canonicalOutcome := telemetry.CanonicalOutcome(outcome)
		h.mu.RLock()
		metrics := h.telemetryMetrics
		h.mu.RUnlock()
		if metrics != nil {
			metrics.ObserveAnalyzeOutcome(canonicalOutcome)
		}
		h.incrementAnalyzeOutcomeCounter(canonicalOutcome)
	}

	h.mu.RLock()
	logger := normalizeLogger(h.logger)
	h.mu.RUnlock()

	r.Body = http.MaxBytesReader(w, r.Body, maxAnalyzeBodyBytes)

	body, err := readBody(r.Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			observeAnalyzeOutcome("request_too_large")
			writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds 1 MiB limit")
			return
		}
		observeAnalyzeOutcome("invalid_json")
		writeError(w, http.StatusBadRequest, "invalid_json", "failed to read request body")
		return
	}

	req, jsonDecoded, missingCode, jsonDecodeErr := parseRawMermaidInput(body)

	contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	jsonContentType := contentType == "application/json" || strings.HasSuffix(contentType, "+json")

	requestHints := make([]responseHint, 0, 1)
	if jsonContentType && !jsonDecoded && jsonDecodeErr != nil && likelyJSONIntendedBody(body) {
		requestHints = append(requestHints, responseHint{
			Code:       "raw_json_decode_failed_fallback_to_text",
			Message:    "request Content-Type is JSON but body failed JSON decoding; falling back to treating body as raw mermaid text",
			Severity:   "info",
			Confidence: 1.0,
		})
	}

	if jsonDecoded && missingCode {
		observeAnalyzeOutcome("missing_code")
		writeError(w, http.StatusBadRequest, "missing_code", "field 'code' is required")
		return
	}

	if req.Code == "" {
		observeAnalyzeOutcome("missing_code")
		writeError(w, http.StatusBadRequest, "missing_code", "request body is empty or does not contain mermaid code")
		return
	}

	if !h.ensureEngineAvailable(w, r) {
		observeAnalyzeOutcome(telemetry.OutcomeInternalError)
		return
	}

	lenientMode := extractAllowUnknownRulesFlag(req.Config)
	cfg, deprecationWarnings, configValidationErr := parseConfig(req.Config, h.engine.KnownRuleIDs(), h.strictConfigSchemaEnabled(), lenientMode)
	if configValidationErr != nil {
		observeAnalyzeOutcome(configValidationErr.Code)
		writeConfigValidationError(w, configValidationErr)
		return
	}

	deprecationWarnings = uniqueStrings(deprecationWarnings)
	emitLegacyConfigWarnings(r.Context(), logger, w, deprecationWarnings)

	normalizedCfg, err := h.engine.NormalizeConfig(cfg)
	if err != nil {
		observeAnalyzeOutcome("invalid_config")
		writeError(w, http.StatusBadRequest, "invalid_config", err.Error())
		return
	}

	releaseParserSlot, ok := h.tryAcquireParserSlot()
	if !ok {
		observeAnalyzeOutcome("server_busy")
		setServerBusyRetryAfterHeader(w)
		writeErrorWithDetailsAndContext(w, r, http.StatusServiceUnavailable, "server_busy", "parser concurrency limit reached; try again", nil)
		return
	}
	defer releaseParserSlot()

	parseStart := time.Now()
	diagram, syntaxErr, err := h.parseWithRequestSettings(req, normalizedCfg)
	parseDuration := time.Since(parseStart)
	if err != nil {
		if errors.Is(err, errInvalidRequest) {
			observeAnalyzeOutcome("invalid_option")
			writeErrorWithDetailsAndContext(w, r, http.StatusBadRequest, "invalid_option", strings.TrimPrefix(err.Error(), errInvalidRequest.Error()+": "), nil)
			return
		}
		outcome := parserFailureOutcome(err)
		h.mu.RLock()
		metrics := h.telemetryMetrics
		h.mu.RUnlock()
		if metrics != nil {
			metrics.ObserveParserDuration(outcome, parseDuration)
			metrics.ObserveParserLatency(outcome, parseDuration)
		}
		observeAnalyzeOutcome(outcome)
		setAnalyzeLogFields(r.Context(), "", outcome, string(model.DiagramTypeUnknown))
		logger.Error("parser failure", "request_id", RequestIDFromContext(r.Context()), "route", r.URL.Path, "method", r.Method, "parser_outcome", outcome, "error", err.Error())
		writeParserFailure(w, r.Context(), logger, err)
		return
	}

	if syntaxErr != nil {
		h.mu.RLock()
		metrics := h.telemetryMetrics
		h.mu.RUnlock()
		if metrics != nil {
			metrics.ObserveParserDuration(telemetry.OutcomeSyntaxError, parseDuration)
			metrics.ObserveParserLatency(telemetry.OutcomeSyntaxError, parseDuration)
		}
		observeAnalyzeOutcome(telemetry.OutcomeSyntaxError)
		diagramType := defaultDiagramTypeForSyntaxError(req.Code)
		setAnalyzeLogFields(r.Context(), "", telemetry.OutcomeSyntaxError, string(diagramType))
		hints := append(requestHints, hintsForSyntaxError(syntaxErr, req.Code)...)
		suggestions := suggestionsFromHints(hints)
		helpSugg := helpForSyntaxError(syntaxErr, req.Code)
		// On syntax errors, only set lint-supported=true if we detected a diagram type
		// AND that type's family supports linting. If no type detected, always false.
		var lintSupported bool
		if diagramType == model.DiagramTypeUnknown {
			lintSupported = false
		} else {
			lintSupported = h.isLintSupported(diagramType.Family())
		}
		resp := analyzeResponse{
			Valid:          false,
			DiagramType:    diagramType,
			LintSupported:  lintSupported,
			RequestID:      RequestIDFromContext(r.Context()),
			Timestamp:      time.Now().UnixMilli(),
			Hints:          hints,
			Suggestions:    suggestions,
			HelpSuggestion: helpSugg,
			Warnings:       deprecationWarnings,
			Meta:           responseMetaForWarnings(deprecationWarnings),
			SyntaxError: &syntaxErrorResponse{
				Message: syntaxErr.Message,
				Line:    syntaxErr.Line,
				Column:  syntaxErr.Column,
			},
			Issues:  []model.Issue{},
			Metrics: defaultMetrics(diagramType),
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	if diagram == nil {
		h.mu.RLock()
		metrics := h.telemetryMetrics
		h.mu.RUnlock()
		if metrics != nil {
			metrics.ObserveParserDuration(telemetry.OutcomeInternalError, parseDuration)
			metrics.ObserveParserLatency(telemetry.OutcomeInternalError, parseDuration)
		}
		observeAnalyzeOutcome(telemetry.OutcomeInternalError)
		setAnalyzeLogFields(r.Context(), "", telemetry.OutcomeInternalError, string(model.DiagramTypeUnknown))
		logger.Error("parser returned nil diagram", "request_id", RequestIDFromContext(r.Context()), "route", r.URL.Path, "method", r.Method)
		writeError(w, http.StatusInternalServerError, "internal_error", "parser returned nil diagram")
		return
	}

	h.mu.RLock()
	metrics := h.telemetryMetrics
	h.mu.RUnlock()
	if metrics != nil {
		metrics.ObserveParserDuration(telemetry.OutcomeLintSuccess, parseDuration)
		metrics.ObserveParserLatency(telemetry.OutcomeLintSuccess, parseDuration)
	}

	family := diagram.Type.Family()
	if !h.isLintSupported(family) {
		observeAnalyzeOutcome("unsupported_diagram_type")
		setAnalyzeLogFields(r.Context(), "", "unsupported_diagram_type", string(diagram.Type))
		unsupportedIssue := model.Issue{
			RuleID:   "unsupported-diagram-type",
			Severity: "info",
			Message:  "diagram type \"" + string(diagram.Type) + "\" is parsed but lint rules are not available yet",
		}
		resp := analyzeResponse{
			Valid:         true,
			DiagramType:   diagram.Type,
			LintSupported: false,
			RequestID:     RequestIDFromContext(r.Context()),
			Timestamp:     time.Now().UnixMilli(),
			SyntaxError:   nil,
			Issues:        []model.Issue{unsupportedIssue},
			Warnings:      deprecationWarnings,
			Meta:          responseMetaForWarnings(deprecationWarnings),
			Hints:         append(requestHints, hintForUnsupportedDiagramType(diagram.Type)),
			Error: &apiErrorDetails{
				Code:    "unsupported_diagram_type",
				Message: "diagram type is parsed but linting is not supported",
			},
			Metrics: zeroMetrics(diagram.Type),
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	ruleMetricsSink := newRequestRuleMetricsSink()
	issues := h.engine.RunWithInstrumentation(diagram, normalizedCfg, ruleMetricsSink)
	for _, ruleMetrics := range ruleMetricsSink.Snapshot() {
		logger.Info(
			"engine rule metrics",
			"request_id", RequestIDFromContext(r.Context()),
			"rule_id", ruleMetrics.RuleID,
			"executions", ruleMetrics.Executions,
			"issues_emitted", ruleMetrics.IssuesEmitted,
			"total_duration_ns", ruleMetrics.TotalDurationNS,
		)
	}
	observeAnalyzeOutcome(telemetry.OutcomeLintSuccess)
	setAnalyzeLogFields(r.Context(), "", telemetry.OutcomeLintSuccess, string(diagram.Type))

	resp := analyzeResponse{
		Valid:         true,
		DiagramType:   diagram.Type,
		LintSupported: h.isLintSupported(diagram.Type.Family()),
		RequestID:     RequestIDFromContext(r.Context()),
		Timestamp:     time.Now().UnixMilli(),
		SyntaxError:   nil,
		Issues:        issues,
		Hints:         requestHints,
		Warnings:      deprecationWarnings,
		Meta:          responseMetaForWarnings(deprecationWarnings),
		Metrics:       computeMetrics(diagram, issues),
	}
	onValid(resp)
}

// AnalyzeSARIF handles POST /analyze/sarif.
// Differs from Analyze in that all responses (including errors) are returned
// in SARIF 2.1.0 format with appropriate HTTP status codes.
func (h *Handler) AnalyzeSARIF(w http.ResponseWriter, r *http.Request) {
	analyzeForSARIF(w, r, h)
}

// analyzeForSARIF is the SARIF-specific analyzer that mirrors analyzeWithCallback
// but returns SARIF-formatted errors instead of JSON errors.
func analyzeForSARIF(w http.ResponseWriter, r *http.Request, h *Handler) {
	observeAnalyzeOutcome := func(outcome string) {
		canonicalOutcome := telemetry.CanonicalOutcome(outcome)
		h.mu.RLock()
		metrics := h.telemetryMetrics
		h.mu.RUnlock()
		if metrics != nil {
			metrics.ObserveAnalyzeOutcome(canonicalOutcome)
		}
		h.incrementAnalyzeOutcomeCounter(canonicalOutcome)
	}

	h.mu.RLock()
	logger := normalizeLogger(h.logger)
	h.mu.RUnlock()

	requestURI := "/analyze/sarif"
	if r.URL != nil {
		requestURI = r.URL.Path
	}
	meta := sarif.RequestMetadata{
		RequestURI:  requestURI,
		ArtifactURI: "",
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxAnalyzeBodyBytes)

	var req analyzeRequest
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&req); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			observeAnalyzeOutcome("request_too_large")
			report := sarif.TransformError(sarif.ErrorInfo{
				Code:    "request_too_large",
				Message: "request body exceeds 1 MiB limit",
			}, meta)
			writeSARIF(w, http.StatusRequestEntityTooLarge, report)
			return
		}
		observeAnalyzeOutcome("invalid_json")
		report := sarif.TransformError(sarif.ErrorInfo{
			Code:    "invalid_json",
			Message: "invalid JSON body",
		}, meta)
		writeSARIF(w, http.StatusBadRequest, report)
		return
	}
	var trailingPayload struct{}
	if err := decoder.Decode(&trailingPayload); err != io.EOF {
		observeAnalyzeOutcome("invalid_json")
		report := sarif.TransformError(sarif.ErrorInfo{
			Code:    "invalid_json",
			Message: "invalid JSON body",
		}, meta)
		writeSARIF(w, http.StatusBadRequest, report)
		return
	}
	if req.Code == "" {
		observeAnalyzeOutcome("missing_code")
		report := sarif.TransformError(sarif.ErrorInfo{
			Code:    "missing_code",
			Message: "field 'code' is required",
		}, meta)
		writeSARIF(w, http.StatusBadRequest, report)
		return
	}

	if h.engine == nil {
		observeAnalyzeOutcome(telemetry.OutcomeInternalError)
		writeSARIFEngineUnavailable(w, meta)
		return
	}

	lenientMode := extractAllowUnknownRulesFlag(req.Config)
	cfg, deprecationWarnings, configValidationErr := parseConfig(req.Config, h.engine.KnownRuleIDs(), h.strictConfigSchemaEnabled(), lenientMode)
	if configValidationErr != nil {
		observeAnalyzeOutcome(configValidationErr.Code)
		statusCode := http.StatusBadRequest
		if configValidationErr.Code == "deprecated_config_format" {
			statusCode = http.StatusBadRequest
		}
		report := sarif.TransformError(sarif.ErrorInfo{
			Code:    configValidationErr.Code,
			Message: configValidationErr.Message,
		}, meta)
		writeSARIF(w, statusCode, report)
		return
	}

	deprecationWarnings = uniqueStrings(deprecationWarnings)
	emitLegacyConfigWarnings(r.Context(), logger, w, deprecationWarnings)

	normalizedCfg, err := h.engine.NormalizeConfig(cfg)
	if err != nil {
		observeAnalyzeOutcome("invalid_config")
		report := sarif.TransformError(sarif.ErrorInfo{
			Code:    "invalid_config",
			Message: err.Error(),
		}, meta)
		writeSARIF(w, http.StatusBadRequest, report)
		return
	}

	releaseParserSlot, ok := h.tryAcquireParserSlot()
	if !ok {
		observeAnalyzeOutcome("server_busy")
		setServerBusyRetryAfterHeader(w)
		report := sarif.TransformError(sarif.ErrorInfo{
			Code:    "server_busy",
			Message: "parser concurrency limit reached; try again",
		}, meta)
		writeSARIF(w, http.StatusServiceUnavailable, report)
		return
	}
	defer releaseParserSlot()

	parseStart := time.Now()
	diagram, syntaxErr, err := h.parseWithRequestSettings(req, normalizedCfg)
	parseDuration := time.Since(parseStart)
	if err != nil {
		if errors.Is(err, errInvalidRequest) {
			observeAnalyzeOutcome("invalid_option")
			report := sarif.TransformError(sarif.ErrorInfo{
				Code:    "invalid_option",
				Message: strings.TrimPrefix(err.Error(), errInvalidRequest.Error()+": "),
			}, meta)
			writeSARIF(w, http.StatusBadRequest, report)
			return
		}
		outcome := parserFailureOutcome(err)
		h.mu.RLock()
		metrics := h.telemetryMetrics
		h.mu.RUnlock()
		if metrics != nil {
			metrics.ObserveParserDuration(outcome, parseDuration)
			metrics.ObserveParserLatency(outcome, parseDuration)
		}
		observeAnalyzeOutcome(outcome)
		setAnalyzeLogFields(r.Context(), "", outcome, string(model.DiagramTypeUnknown))
		logger.Error("parser failure", "request_id", RequestIDFromContext(r.Context()), "route", r.URL.Path, "method", r.Method, "parser_outcome", outcome, "error", err.Error())
		statusCode, errorCode, errorMsg := parserFailureDetails(err)
		report := sarif.TransformError(sarif.ErrorInfo{
			Code:    errorCode,
			Message: errorMsg,
		}, meta)
		writeSARIF(w, statusCode, report)
		return
	}

	if syntaxErr != nil {
		h.mu.RLock()
		metrics := h.telemetryMetrics
		h.mu.RUnlock()
		if metrics != nil {
			metrics.ObserveParserDuration(telemetry.OutcomeSyntaxError, parseDuration)
			metrics.ObserveParserLatency(telemetry.OutcomeSyntaxError, parseDuration)
		}
		observeAnalyzeOutcome(telemetry.OutcomeSyntaxError)
		diagramType := defaultDiagramTypeForSyntaxError(req.Code)
		setAnalyzeLogFields(r.Context(), "", telemetry.OutcomeSyntaxError, string(diagramType))

		// For syntax errors, include the error in SARIF format
		report := sarif.TransformError(sarif.ErrorInfo{
			Code:    "syntax_error",
			Message: syntaxErr.Message,
		}, meta)
		writeSARIF(w, http.StatusOK, report)
		return
	}

	if diagram == nil {
		h.mu.RLock()
		metrics := h.telemetryMetrics
		h.mu.RUnlock()
		if metrics != nil {
			metrics.ObserveParserDuration(telemetry.OutcomeInternalError, parseDuration)
			metrics.ObserveParserLatency(telemetry.OutcomeInternalError, parseDuration)
		}
		observeAnalyzeOutcome(telemetry.OutcomeInternalError)
		setAnalyzeLogFields(r.Context(), "", telemetry.OutcomeInternalError, string(model.DiagramTypeUnknown))
		logger.Error("parser returned nil diagram", "request_id", RequestIDFromContext(r.Context()), "route", r.URL.Path, "method", r.Method)
		report := sarif.TransformError(sarif.ErrorInfo{
			Code:    "internal_error",
			Message: "parser returned nil diagram",
		}, meta)
		writeSARIF(w, http.StatusInternalServerError, report)
		return
	}

	h.mu.RLock()
	metrics := h.telemetryMetrics
	h.mu.RUnlock()
	if metrics != nil {
		metrics.ObserveParserDuration(telemetry.OutcomeLintSuccess, parseDuration)
		metrics.ObserveParserLatency(telemetry.OutcomeLintSuccess, parseDuration)
	}

	family := diagram.Type.Family()
	if !h.isLintSupported(family) {
		observeAnalyzeOutcome("unsupported_diagram_type")
		setAnalyzeLogFields(r.Context(), "", "unsupported_diagram_type", string(diagram.Type))
		// For unsupported diagram types, return an error in SARIF format
		report := sarif.TransformError(sarif.ErrorInfo{
			Code:    "unsupported_diagram_type",
			Message: "diagram type \"" + string(diagram.Type) + "\" is parsed but lint rules are not available yet",
		}, meta)
		writeSARIF(w, http.StatusOK, report)
		return
	}

	ruleMetricsSink := newRequestRuleMetricsSink()
	issues := h.engine.RunWithInstrumentation(diagram, normalizedCfg, ruleMetricsSink)
	for _, ruleMetrics := range ruleMetricsSink.Snapshot() {
		logger.Info(
			"engine rule metrics",
			"request_id", RequestIDFromContext(r.Context()),
			"rule_id", ruleMetrics.RuleID,
			"executions", ruleMetrics.Executions,
			"issues_emitted", ruleMetrics.IssuesEmitted,
			"total_duration_ns", ruleMetrics.TotalDurationNS,
		)
	}
	observeAnalyzeOutcome(telemetry.OutcomeLintSuccess)
	setAnalyzeLogFields(r.Context(), "", telemetry.OutcomeLintSuccess, string(diagram.Type))

	// For successful analysis, return SARIF with lint results
	requestURI = "/analyze/sarif"
	if r.URL != nil {
		requestURI = r.URL.Path
	}
	report := sarif.Transform(issues, sarif.RequestMetadata{
		RequestURI:  requestURI,
		ArtifactURI: "",
	})
	writeSARIF(w, http.StatusOK, report)
}

func emitLegacyConfigWarnings(ctx context.Context, logger Logger, w http.ResponseWriter, warnings []string) {
	if len(warnings) == 0 {
		return
	}
	w.Header().Set("Deprecation", "true")
	for _, warning := range warnings {
		w.Header().Add("Warning", "299 - \""+warning+"\"")
	}
	for _, warning := range warnings {
		logger.Warn(
			"legacy config format received",
			"request_id", RequestIDFromContext(ctx),
			"warning", warning,
		)
	}
}

func responseMetaForWarnings(warnings []string) *responseMeta {
	structured := buildResponseWarnings(warnings)
	if len(structured) == 0 {
		return nil
	}
	return &responseMeta{Warnings: structured}
}

func buildResponseWarnings(warnings []string) []responseWarning {
	if len(warnings) == 0 {
		return nil
	}
	respWarnings := make([]responseWarning, 0, len(warnings))
	for _, warning := range warnings {
		replacement := ""
		if parts := strings.SplitN(warning, "Example: ", 2); len(parts) == 2 {
			replacement = strings.TrimSpace(parts[1])
		}
		respWarnings = append(respWarnings, responseWarning{
			Code:        "legacy_config_format",
			Message:     warning,
			Replacement: replacement,
		})
	}
	return respWarnings
}

func uniqueStrings(values []string) []string {
	if len(values) == 0 {
		return values
	}
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

func defaultDiagramTypeForSyntaxError(code string) model.DiagramType {
	firstLine := strings.TrimSpace(strings.SplitN(code, "\n", 2)[0])
	switch {
	case strings.HasPrefix(firstLine, "graph"), strings.HasPrefix(firstLine, "flowchart"):
		return model.DiagramTypeFlowchart
	case strings.HasPrefix(firstLine, "sequenceDiagram"):
		return model.DiagramTypeSequence
	case strings.HasPrefix(firstLine, "classDiagram"):
		return model.DiagramTypeClass
	case strings.HasPrefix(firstLine, "erDiagram"):
		return model.DiagramTypeER
	case strings.HasPrefix(firstLine, "stateDiagram"):
		return model.DiagramTypeState
	default:
		return model.DiagramTypeUnknown
	}
}

func defaultMetrics(diagramType model.DiagramType) *metricsResponse {
	return &metricsResponse{
		NodeCount:             0,
		EdgeCount:             0,
		DisconnectedNodeCount: 0,
		DuplicateNodeCount:    0,
		MaxFanin:              0,
		MaxFanout:             0,
		DiagramType:           diagramType,
		IssueCounts: &issueCountsResponse{
			BySeverity: map[string]int{},
			ByRule:     map[string]int{},
		},
	}
}

type syntaxInputSignals struct {
	trimmedCode                 string
	firstLine                   string
	firstDiagramLine            int
	firstLineTypoOriginal       string
	firstLineTypoCanonical      string
	diagramType                 model.DiagramType
	unsupportedDiagramKeyword   string
	hasGraphviz                 bool
	hasYAMLFrontmatter          bool
	hasTabs                     bool
	tabLine                     int
	tabColumn                   int
	hasFlowchartSingleArrow     bool
	missingDiagramTypeLikely    bool
	hasMarkdownFence            bool
	hasStateDiagramKeyword      bool
	stateSyntaxErrorMentioned   bool
	hasSmartQuotes              bool
	smartPunctuationLine        int
	smartPunctuationColumn      int
	hasUnicodeArrowDash         bool
	hasFlowchartLowercaseEnd    bool
	hasMalformedBracketClose    bool
	hasUnterminatedEdgeLabel    bool
	unterminatedEdgeLabelLine   int
	unterminatedEdgeLabelColumn int
	hasUnterminatedQuotedLabel  bool
	unterminatedQuoteLine       int
	unterminatedQuoteColumn     int
	hasUnquotedHTMLLabelMarkup  bool
	htmlLabelMarkupLine         int
	htmlLabelMarkupColumn       int
	hasNonMermaidPreamble       bool
}

func firstRecognizedDiagramLine(lines []string) int {
	for i, line := range lines {
		if isDiagramTypeKeyword(strings.TrimSpace(line)) {
			return i + 1
		}
	}
	return 0
}

func looksLikeProsePreambleLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return false
	}

	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "- ") || strings.HasPrefix(lower, "* ") || strings.HasPrefix(lower, "+ ") {
		return true
	}
	if len(lower) > 2 && lower[0] >= '0' && lower[0] <= '9' {
		if dotIdx := strings.Index(lower, ". "); dotIdx > 0 {
			return true
		}
	}

	words := strings.Fields(trimmed)
	if len(words) >= 3 {
		if strings.ContainsAny(trimmed, ".:;!?") {
			return true
		}
		for _, marker := range []string{"this diagram", "diagram shows", "overview", "summary", "notes:"} {
			if strings.Contains(lower, marker) {
				return true
			}
		}
	}

	return false
}

func hasProseBeforeFirstDiagramHeader(lines []string, headerLine int) bool {
	if headerLine <= 1 {
		return false
	}
	for _, line := range lines[:headerLine-1] {
		if looksLikeProsePreambleLine(line) {
			return true
		}
	}
	return false
}

func normalizeDiagramTypeHeaderToken(header string) string {
	var b strings.Builder
	b.Grow(len(header))
	for _, r := range strings.ToLower(strings.TrimSpace(header)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func detectDiagramTypeHeaderTypo(firstLine string) (string, string, bool) {
	firstToken := strings.TrimSpace(firstLine)
	if firstToken == "" {
		return "", "", false
	}
	if splitAt := strings.IndexAny(firstToken, " \t\r"); splitAt >= 0 {
		firstToken = firstToken[:splitAt]
	}

	normalizedToken := normalizeDiagramTypeHeaderToken(firstToken)
	if normalizedToken == "" {
		return "", "", false
	}

	canonicalByNormalized := map[string]string{
		"flowchart":       "flowchart",
		"graph":           "graph",
		"sequence":        "sequenceDiagram",
		"sequencediagram": "sequenceDiagram",
		"class":           "classDiagram",
		"classdiagram":    "classDiagram",
		"erdiagram":       "erDiagram",
		"statediagram":    "stateDiagram",
		"statediagramv2":  "stateDiagram-v2",
	}

	canonical, ok := canonicalByNormalized[normalizedToken]
	if !ok {
		return "", "", false
	}
	if firstToken == canonical {
		return "", "", false
	}

	return firstToken, canonical, true
}

func unsupportedDiagramKeywordFromFirstLine(firstLine string) string {
	firstToken := strings.TrimSpace(strings.ToLower(firstLine))
	if firstToken == "" {
		return ""
	}
	if splitAt := strings.IndexAny(firstToken, " \t\r"); splitAt >= 0 {
		firstToken = firstToken[:splitAt]
	}
	firstToken = strings.Trim(firstToken, ":")

	switch firstToken {
	case "gantt", "pie":
		return firstToken
	default:
		return ""
	}
}

func appliesToFirstLineWithDiagram(diagramType model.DiagramType) *responseHintAppliesTo {
	appliesTo := &responseHintAppliesTo{Line: 1}
	if diagramType != model.DiagramTypeUnknown && diagramType != "" {
		appliesTo.DiagramType = diagramType
	}
	return appliesTo
}

func hasFlowchartUnterminatedEdgeLabel(code string) (int, int, bool) {
	edgeOperators := []string{"-->", "---", "-.-", "==>", "===", "<--", "<->", "<-->"}

	for idx, line := range strings.Split(code, "\n") {
		pipeCount := strings.Count(line, "|")
		if pipeCount == 0 {
			continue
		}

		hasEdgeOperator := false
		for _, op := range edgeOperators {
			if strings.Contains(line, op) {
				hasEdgeOperator = true
				break
			}
		}
		if hasEdgeOperator && pipeCount%2 != 0 {
			col := strings.Index(line, "|") + 1
			if col < 1 {
				col = 1
			}
			return idx + 1, col, true
		}
	}

	return 0, 0, false
}

func lineHasUnterminatedQuotedLabel(line string) (int, bool) {
	if !strings.Contains(line, "\"") {
		return 0, false
	}

	quoteCount := 0
	escaped := false
	for _, r := range line {
		if escaped {
			escaped = false
			continue
		}
		if r == '\\' {
			escaped = true
			continue
		}
		if r == '"' {
			quoteCount++
		}
	}

	if quoteCount%2 == 0 {
		return 0, false
	}

	// Limit this signal to common Mermaid label contexts.
	if strings.Contains(line, "[") || strings.Contains(line, "|") {
		col := strings.Index(line, "\"") + 1
		if col < 1 {
			col = 1
		}
		return col, true
	}

	return 0, false
}

func hasUnterminatedQuotedLabel(code string) (int, int, bool) {
	for idx, line := range strings.Split(code, "\n") {
		if col, ok := lineHasUnterminatedQuotedLabel(line); ok {
			return idx + 1, col, true
		}
	}
	return 0, 0, false
}

func isWrappedInMatchingQuotes(value string) bool {
	trimmed := strings.TrimSpace(value)
	if len(trimmed) < 2 {
		return false
	}
	if (trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"') || (trimmed[0] == '\'' && trimmed[len(trimmed)-1] == '\'') {
		return true
	}
	return false
}

func angleMarkupIndex(value string) int {
	lower := strings.ToLower(value)
	if idx := strings.Index(lower, "<br>"); idx >= 0 {
		return idx
	}
	if idx := strings.Index(lower, "<br/>"); idx >= 0 {
		return idx
	}

	for i := 0; i < len(value); i++ {
		if value[i] != '<' {
			continue
		}
		closing := strings.IndexByte(value[i+1:], '>')
		if closing < 0 {
			continue
		}
		token := strings.TrimSpace(value[i+1 : i+1+closing])
		if token == "" {
			continue
		}
		first := token[0]
		if (first >= 'a' && first <= 'z') || (first >= 'A' && first <= 'Z') || first == '/' {
			return i
		}
	}
	return -1
}

func detectFlowchartUnquotedHTMLLabelMarkup(code string) (int, int, bool) {
	lines := strings.Split(code, "\n")
	if len(lines) == 0 {
		return 0, 0, false
	}

	firstLine := strings.TrimSpace(strings.ToLower(lines[0]))
	if !(strings.HasPrefix(firstLine, "flowchart") || strings.HasPrefix(firstLine, "graph")) {
		return 0, 0, false
	}

	type labelDelim struct {
		open  byte
		close byte
	}
	delimiters := []labelDelim{{open: '[', close: ']'}, {open: '{', close: '}'}}

	for lineIdx, line := range lines {
		for _, delim := range delimiters {
			for i := 0; i < len(line); i++ {
				if line[i] != delim.open {
					continue
				}

				depth := 1
				end := -1
				for j := i + 1; j < len(line); j++ {
					if line[j] == delim.open {
						depth++
					}
					if line[j] == delim.close {
						depth--
						if depth == 0 {
							end = j
							break
						}
					}
				}
				if end <= i+1 {
					continue
				}

				label := strings.TrimSpace(line[i+1 : end])
				if isWrappedInMatchingQuotes(label) {
					i = end
					continue
				}
				if rel := angleMarkupIndex(label); rel >= 0 {
					return lineIdx + 1, i + 1 + rel + 1, true
				}
				i = end
			}
		}
	}

	return 0, 0, false
}

func scanSmartPunctuation(code string) (int, int, bool, bool) {
	for idx, line := range strings.Split(code, "\n") {
		for col, r := range line {
			switch r {
			case '“', '”', '‘', '’':
				return idx + 1, col + 1, true, false
			case '—', '–':
				if strings.HasPrefix(line[col:], "—>") || strings.HasPrefix(line[col:], "–>") || strings.HasPrefix(line[col:], "—->") || strings.HasPrefix(line[col:], "–->") {
					return idx + 1, col + 1, false, true
				}
			}
		}
	}

	return 0, 0, false, false
}

func findFirstTab(code string) (int, int, bool) {
	for idx, line := range strings.Split(code, "\n") {
		if col := strings.Index(line, "\t"); col >= 0 {
			return idx + 1, col + 1, true
		}
	}
	return 0, 0, false
}

func stripQuotedText(line string) string {
	var b strings.Builder
	b.Grow(len(line))

	inSingleQuote := false
	inDoubleQuote := false
	escaped := false

	for _, r := range line {
		if escaped {
			escaped = false
			continue
		}

		if r == '\\' && (inSingleQuote || inDoubleQuote) {
			escaped = true
			continue
		}

		if !inDoubleQuote && r == '\'' {
			inSingleQuote = !inSingleQuote
			continue
		}
		if !inSingleQuote && r == '"' {
			inDoubleQuote = !inDoubleQuote
			continue
		}

		if !inSingleQuote && !inDoubleQuote {
			b.WriteRune(r)
		}
	}

	return b.String()
}

func detectGraphvizHeader(lines []string) bool {
	for _, rawLine := range lines {
		line := strings.TrimSpace(stripQuotedText(rawLine))
		if line == "" {
			continue
		}

		token := strings.ToLower(line)
		if splitAt := strings.IndexAny(token, " \t\r{[=(;,"); splitAt >= 0 {
			token = token[:splitAt]
		}

		if token == "digraph" || token == "rankdir" {
			return true
		}
	}

	return false
}

func detectReservedEndToken(lines []string) bool {
	for i, line := range lines {
		if i == 0 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(stripQuotedText(line)), "end") {
			return true
		}
	}
	return false
}

func detectBracketMismatchNearError(lines []string, errLine int) bool {
	if len(lines) == 0 {
		return false
	}

	start := 0
	end := len(lines) - 1
	if errLine > 0 {
		center := errLine - 1
		if center < 0 {
			center = 0
		}
		if center >= len(lines) {
			center = len(lines) - 1
		}
		start = center - 2
		if start < 0 {
			start = 0
		}
		end = center + 2
		if end >= len(lines) {
			end = len(lines) - 1
		}
	}

	openBrackets := 0
	closeBrackets := 0
	for i := start; i <= end; i++ {
		line := stripQuotedText(lines[i])
		openBrackets += strings.Count(line, "[")
		closeBrackets += strings.Count(line, "]")

		if strings.Contains(line, "[[") && strings.Count(line, "]]") < strings.Count(line, "[[") {
			return true
		}
	}

	return (openBrackets+closeBrackets) > 0 && openBrackets != closeBrackets
}

func analyzeInputSignals(code string, syntaxErr *parser.SyntaxError) syntaxInputSignals {
	trimmed := strings.TrimSpace(code)
	lines := strings.Split(code, "\n")
	firstLine := strings.TrimSpace(lines[0])
	firstDiagramLine := firstRecognizedDiagramLine(lines)
	lowerCode := strings.ToLower(code)
	lowerErr := ""
	if syntaxErr != nil {
		lowerErr = strings.ToLower(syntaxErr.Message)
	}

	errLine := 0
	if syntaxErr != nil {
		errLine = syntaxErr.Line
	}

	missingDiagramTypeLikely := false
	unsupportedDiagramKeyword := unsupportedDiagramKeywordFromFirstLine(firstLine)
	typoOriginal, typoCanonical, hasDiagramTypeHeaderTypo := detectDiagramTypeHeaderTypo(firstLine)
	if syntaxErr != nil && (strings.Contains(syntaxErr.Message, "No diagram type") || strings.Contains(syntaxErr.Message, "Unexpected")) {
		missingDiagramTypeLikely = !isDiagramTypeKeyword(firstLine) && unsupportedDiagramKeyword == "" && !hasDiagramTypeHeaderTypo
	}

	tabLine, tabColumn, hasTabs := findFirstTab(code)
	smartLine, smartColumn, hasSmartQuotes, hasUnicodeArrowDash := scanSmartPunctuation(code)
	unterminatedEdgeLabelLine, unterminatedEdgeLabelColumn, hasUnterminatedEdgeLabel := hasFlowchartUnterminatedEdgeLabel(code)
	unterminatedQuoteLine, unterminatedQuoteColumn, hasUnterminatedQuotedLabel := hasUnterminatedQuotedLabel(code)
	htmlLabelMarkupLine, htmlLabelMarkupColumn, hasUnquotedHTMLLabelMarkup := detectFlowchartUnquotedHTMLLabelMarkup(code)

	return syntaxInputSignals{
		trimmedCode:                 trimmed,
		firstLine:                   firstLine,
		firstDiagramLine:            firstDiagramLine,
		firstLineTypoOriginal:       typoOriginal,
		firstLineTypoCanonical:      typoCanonical,
		diagramType:                 defaultDiagramTypeForSyntaxError(code),
		unsupportedDiagramKeyword:   unsupportedDiagramKeyword,
		hasGraphviz:                 detectGraphvizHeader(lines),
		hasYAMLFrontmatter:          strings.HasPrefix(trimmed, "---"),
		hasTabs:                     hasTabs,
		tabLine:                     tabLine,
		tabColumn:                   tabColumn,
		hasFlowchartSingleArrow:     (strings.HasPrefix(firstLine, "flowchart") || strings.HasPrefix(firstLine, "graph")) && strings.Contains(strings.ReplaceAll(code, "-->", ""), "->"),
		missingDiagramTypeLikely:    missingDiagramTypeLikely,
		hasMarkdownFence:            strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "```mermaid"),
		hasStateDiagramKeyword:      strings.Contains(lowerCode, "statediagram"),
		stateSyntaxErrorMentioned:   strings.Contains(lowerErr, "state") && (strings.Contains(lowerErr, "syntax") || strings.Contains(lowerErr, "parse") || strings.Contains(lowerErr, "expect")),
		hasSmartQuotes:              hasSmartQuotes,
		smartPunctuationLine:        smartLine,
		smartPunctuationColumn:      smartColumn,
		hasUnicodeArrowDash:         hasUnicodeArrowDash,
		hasFlowchartLowercaseEnd:    (strings.HasPrefix(firstLine, "flowchart") || strings.HasPrefix(firstLine, "graph")) && detectReservedEndToken(lines),
		hasMalformedBracketClose:    detectBracketMismatchNearError(lines, errLine),
		hasUnterminatedEdgeLabel:    hasUnterminatedEdgeLabel,
		unterminatedEdgeLabelLine:   unterminatedEdgeLabelLine,
		unterminatedEdgeLabelColumn: unterminatedEdgeLabelColumn,
		hasUnterminatedQuotedLabel:  hasUnterminatedQuotedLabel,
		unterminatedQuoteLine:       unterminatedQuoteLine,
		unterminatedQuoteColumn:     unterminatedQuoteColumn,
		hasUnquotedHTMLLabelMarkup:  hasUnquotedHTMLLabelMarkup,
		htmlLabelMarkupLine:         htmlLabelMarkupLine,
		htmlLabelMarkupColumn:       htmlLabelMarkupColumn,
		hasNonMermaidPreamble:       hasProseBeforeFirstDiagramHeader(lines, firstDiagramLine),
	}
}

func appliesToFromLocation(signalLine int, signalColumn int, syntaxErr *parser.SyntaxError, diagramType model.DiagramType) *responseHintAppliesTo {
	line := signalLine
	column := signalColumn
	if line <= 0 && syntaxErr != nil {
		line = syntaxErr.Line
	}
	if column <= 0 && syntaxErr != nil {
		column = syntaxErr.Column
	}

	return &responseHintAppliesTo{Line: line, Column: column, DiagramType: diagramType}
}

// hintsForSyntaxError analyzes a syntax error and code to provide smart, actionable hints.
func hintsForSyntaxError(syntaxErr *parser.SyntaxError, code string) []responseHint {
	hints := make([]responseHint, 0, 9)
	signals := analyzeInputSignals(code, syntaxErr)
	diagramType := signals.diagramType

	// Detect Graphviz syntax.
	if signals.hasGraphviz {
		hints = append(hints, responseHint{
			Code:       "graphviz_syntax_detected",
			Message:    "This looks like Graphviz syntax. Use Mermaid syntax instead: 'flowchart TD' for directed graphs.",
			Severity:   "warning",
			Confidence: 0.99,
			AppliesTo:  &responseHintAppliesTo{DiagramType: diagramType},
			FixExample: "flowchart TD\n  A --> B",
		})
	}

	// Detect YAML frontmatter.
	if signals.hasYAMLFrontmatter {
		hints = append(hints, responseHint{
			Code:       "yaml_frontmatter_detected",
			Message:    "Remove YAML frontmatter (---); Mermaid code should start directly with the diagram type.",
			Severity:   "warning",
			Confidence: 0.95,
			AppliesTo:  &responseHintAppliesTo{Line: 1, DiagramType: diagramType},
			FixExample: "flowchart TD\n  A --> B",
		})
	}

	// Detect tabs instead of spaces.
	if signals.hasTabs {
		hints = append(hints, responseHint{
			Code:       "tab_indentation_detected",
			Message:    "Replace tabs with spaces (Mermaid uses space indentation).",
			Severity:   "info",
			Confidence: 0.98,
			AppliesTo:  appliesToFromLocation(signals.tabLine, signals.tabColumn, syntaxErr, diagramType),
			FixExample: "    A --> B",
		})
	}

	// Detect arrow syntax issues based on error message and code content.
	if signals.hasFlowchartSingleArrow {
		hints = append(hints, responseHint{
			Code:       "flowchart_arrow_operator_detected",
			Message:    "Use '-->' for flowchart connections, not '->'.",
			Severity:   "warning",
			Confidence: 0.97,
			AppliesTo:  &responseHintAppliesTo{Line: syntaxErr.Line, Column: syntaxErr.Column, DiagramType: diagramType},
			FixExample: "A --> B",
		})
	}

	if signals.hasMarkdownFence {
		hints = append(hints, responseHint{
			Code:       "markdown_fence_detected",
			Message:    "Remove Markdown code fences (``` or ```mermaid); send raw Mermaid text only.",
			Severity:   "warning",
			Confidence: 0.99,
			AppliesTo:  &responseHintAppliesTo{Line: 1, DiagramType: diagramType},
			FixExample: "flowchart TD\n  A --> B",
		})
	}

	if signals.hasNonMermaidPreamble {
		hints = append(hints, responseHint{
			Code:       "non_mermaid_preamble_detected",
			Message:    "Remove descriptive prose/markdown before the diagram. Start line 1 with a Mermaid diagram type keyword.",
			Severity:   "warning",
			Confidence: 0.96,
			AppliesTo:  &responseHintAppliesTo{Line: 1, DiagramType: diagramType},
			FixExample: "flowchart TD\n  A --> B",
		})
	}

	if signals.hasStateDiagramKeyword && signals.stateSyntaxErrorMentioned {
		hints = append(hints, responseHint{
			Code:       "state_diagram_variant_migration",
			Message:    "State diagram syntax mismatch detected. Try `stateDiagram-v2` and Mermaid state transitions like `[*] --> Idle`.",
			Severity:   "warning",
			Confidence: 0.96,
			AppliesTo:  &responseHintAppliesTo{DiagramType: model.DiagramTypeState},
			FixExample: "stateDiagram-v2\n  [*] --> Idle",
		})
	}

	if signals.hasSmartQuotes || signals.hasUnicodeArrowDash {
		hints = append(hints, responseHint{
			Code:       "smart_punctuation_detected",
			Message:    "Replace smart quotes/dashes with plain ASCII characters (" + `"` + `'` + `, -, -->` + ").",
			Severity:   "warning",
			Confidence: 0.98,
			AppliesTo:  appliesToFromLocation(signals.smartPunctuationLine, signals.smartPunctuationColumn, syntaxErr, diagramType),
			FixExample: "A --> B\nC[\"Quoted label\"]",
		})
	}

	if signals.hasFlowchartLowercaseEnd {
		hints = append(hints, responseHint{
			Code:       "flowchart_reserved_end_keyword",
			Message:    "`end` is reserved in flowcharts. If used as a node label/id, rename it (for example `EndNode`).",
			Severity:   "warning",
			Confidence: 0.92,
			AppliesTo:  &responseHintAppliesTo{DiagramType: model.DiagramTypeFlowchart},
			FixExample: "flowchart TD\n  Start --> EndNode",
		})
	}

	if signals.hasMalformedBracketClose {
		hints = append(hints, responseHint{
			Code:       "malformed_label_brackets",
			Message:    "Unbalanced label delimiters detected. Check that every '[' has a matching ']'.",
			Severity:   "warning",
			Confidence: 0.91,
			AppliesTo:  &responseHintAppliesTo{Line: syntaxErr.Line, Column: syntaxErr.Column, DiagramType: diagramType},
			FixExample: "A[Start] --> B[End]",
		})
	}

	if signals.hasUnterminatedEdgeLabel {
		hints = append(hints, responseHint{
			Code:       "unterminated_edge_label",
			Message:    "Edge labels must be wrapped with both pipes, e.g. `A -->|No| B`.",
			Severity:   "warning",
			Confidence: 0.96,
			AppliesTo:  appliesToFromLocation(signals.unterminatedEdgeLabelLine, signals.unterminatedEdgeLabelColumn, syntaxErr, diagramType),
			FixExample: "Decision -->|No| Retry",
		})
	}

	if signals.hasUnterminatedQuotedLabel {
		hints = append(hints, responseHint{
			Code:       "unterminated_quoted_label",
			Message:    "Quoted labels must close with a matching quote on the same line (escaped quotes like \\\" are ignored).",
			Severity:   "warning",
			Confidence: 0.95,
			AppliesTo:  appliesToFromLocation(signals.unterminatedQuoteLine, signals.unterminatedQuoteColumn, syntaxErr, diagramType),
			FixExample: "A[\"Start\"] --> B\nA -->|\"Yes\"| B",
		})
	}
	if signals.hasUnquotedHTMLLabelMarkup {
		hints = append(hints, responseHint{
			Code:       "html_label_markup_detected",
			Message:    "Node labels with HTML-like markup (for example <br/> or <tag>) should be wrapped in quotes.",
			Severity:   "warning",
			Confidence: 0.97,
			AppliesTo:  appliesToFromLocation(signals.htmlLabelMarkupLine, signals.htmlLabelMarkupColumn, syntaxErr, diagramType),
			FixExample: "flowchart TD\n  C2{\"Has it been<br/>~15 days?\"}",
		})
	}

	if signals.unsupportedDiagramKeyword == "gantt" {
		hints = append(hints, responseHint{
			Code:       "unsupported_diagram_type_gantt",
			Message:    "`gantt` diagram parsing is currently unavailable in merm8. Consider using `flowchart` for task dependencies or `sequenceDiagram` for timeline-style interactions.",
			Severity:   "warning",
			Confidence: 0.99,
			AppliesTo:  appliesToFirstLineWithDiagram(diagramType),
			FixExample: "flowchart TD\n  Plan --> Build\n  Build --> Launch",
		})
	}

	if signals.unsupportedDiagramKeyword == "pie" {
		hints = append(hints, responseHint{
			Code:       "unsupported_diagram_type_pie",
			Message:    "`pie` diagram parsing is currently unavailable in merm8. Consider a `flowchart` (or `sequenceDiagram` when describing interactions) as a supported substitute.",
			Severity:   "warning",
			Confidence: 0.99,
			AppliesTo:  appliesToFirstLineWithDiagram(diagramType),
			FixExample: "flowchart TD\n  Total --> SegmentA\n  Total --> SegmentB",
		})
	}

	if signals.firstLineTypoCanonical != "" {
		hints = append(hints, responseHint{
			Code:       "diagram_type_header_typo",
			Message:    fmt.Sprintf("Line 1 diagram type header looks malformed: `%s` -> `%s`.", signals.firstLineTypoOriginal, signals.firstLineTypoCanonical),
			Severity:   "warning",
			Confidence: 0.99,
			AppliesTo:  &responseHintAppliesTo{Line: 1},
			FixExample: signals.firstLineTypoCanonical + "\n  A --> B",
		})
	}

	// Detect missing diagram type keyword.
	if signals.missingDiagramTypeLikely {
		hints = append(hints, responseHint{
			Code:       "missing_diagram_type_keyword",
			Message:    "Start your diagram with a type keyword: 'flowchart TD', 'sequenceDiagram', 'classDiagram', 'erDiagram', or 'stateDiagram-v2'.",
			Severity:   "warning",
			Confidence: 0.90,
			AppliesTo:  &responseHintAppliesTo{Line: 1},
			FixExample: "flowchart TD\n  A --> B",
		})
	}

	sort.SliceStable(hints, func(i, j int) bool {
		if hints[i].Confidence == hints[j].Confidence {
			return hints[i].Code < hints[j].Code
		}
		return hints[i].Confidence > hints[j].Confidence
	})

	deduped := make([]responseHint, 0, len(hints))
	seenCodes := make(map[string]struct{}, len(hints))
	for _, hint := range hints {
		if _, exists := seenCodes[hint.Code]; exists {
			continue
		}
		seenCodes[hint.Code] = struct{}{}
		deduped = append(deduped, hint)
	}

	if syntaxErr != nil && len(deduped) == 0 {
		syntaxCtx := syntaxErrorLineContext(code, syntaxErr)
		deduped = append(deduped, responseHint{
			Code:       "generic_syntax_error",
			Message:    genericSyntaxHintMessage(syntaxCtx),
			Severity:   "warning",
			Confidence: 0.70,
			AppliesTo: &responseHintAppliesTo{
				Line:        syntaxErr.Line,
				Column:      syntaxErr.Column,
				DiagramType: diagramType,
			},
			FixExample: "flowchart TD\n  A --> B",
		})
	}

	return deduped
}

func suggestionsFromHints(hints []responseHint) []string {
	if len(hints) == 0 {
		return nil
	}
	suggestions := make([]string, 0, len(hints))
	for _, hint := range hints {
		suggestions = append(suggestions, hint.Message)
	}
	return suggestions
}

// helpForSyntaxError generates structured remediation guidance for syntax errors.
// It returns the primary help suggestion based on the error type and code context.
func helpForSyntaxError(syntaxErr *parser.SyntaxError, code string) *helpSuggestion {
	lines := strings.Split(code, "\n")
	signals := analyzeInputSignals(code, syntaxErr)
	syntaxCtx := syntaxErrorLineContext(code, syntaxErr)

	// Detect Graphviz syntax (high confidence error)
	if signals.hasGraphviz {
		return &helpSuggestion{
			Title:          "Graphviz syntax detected",
			Explanation:    "This looks like Graphviz (GraphQL visualization) syntax. merm8 uses Mermaid diagrams, which have different syntax.",
			WrongExample:   "digraph G {\n  A -> B -> C\n}",
			CorrectExample: "flowchart TD\n  A --> B --> C",
			DocLink:        "#common-mistakes",
			FixAction:      "Replace Graphviz syntax (digraph, rankdir, etc.) with Mermaid diagram type keywords (flowchart, sequenceDiagram, etc.)",
		}
	}

	// Detect YAML frontmatter
	if signals.hasYAMLFrontmatter {
		return &helpSuggestion{
			Title:          "YAML frontmatter not supported",
			Explanation:    "Mermaid code should not include YAML frontmatter. Remove the --- lines and start directly with the diagram type.",
			WrongExample:   "---\ntitle: My Diagram\n---\nflowchart TD\n  A --> B",
			CorrectExample: "flowchart TD\n  A --> B",
			DocLink:        "#yaml-frontmatter",
			FixAction:      "Remove the YAML frontmatter (--- lines) from the start of your diagram",
		}
	}

	if signals.hasMarkdownFence {
		return &helpSuggestion{
			Title:          "Markdown code fence detected",
			Explanation:    "The analyzer expects Mermaid source only, not Markdown fences. Remove surrounding ``` or ```mermaid lines.",
			WrongExample:   "```mermaid\nflowchart TD\n  A --> B\n```",
			CorrectExample: "flowchart TD\n  A --> B",
			DocLink:        "#common-mistakes",
			FixAction:      "Remove Markdown fences before sending Mermaid to /v1/analyze or /v1/analyze/raw",
		}
	}

	if signals.hasNonMermaidPreamble {
		return &helpSuggestion{
			Title:          "Non-Mermaid preamble detected",
			Explanation:    "Remove prose or Markdown list text before the diagram. Mermaid input should start with a diagram type keyword on line 1.",
			WrongExample:   "This diagram shows approval routing.\n- Start at Intake\nflowchart TD\n  A --> B",
			CorrectExample: "flowchart TD\n  A --> B",
			DocLink:        "#diagram-types",
			FixAction:      "Delete descriptive preamble lines and put the Mermaid diagram type (`flowchart`, `sequenceDiagram`, etc.) on line 1",
		}
	}

	if signals.hasSmartQuotes || signals.hasUnicodeArrowDash {
		return &helpSuggestion{
			Title:          "Smart punctuation detected",
			Explanation:    "Copied text can replace ASCII quotes/dashes with typographic characters that Mermaid cannot parse in operators or labels.",
			WrongExample:   "flowchart TD\n  A —> B\n  B[“Quoted”]",
			CorrectExample: "flowchart TD\n  A --> B\n  B[\"Quoted\"]",
			DocLink:        "#arrow-syntax",
			FixAction:      "Replace typographic quotes/dashes with plain ASCII characters",
		}
	}

	if signals.hasUnterminatedQuotedLabel {
		return &helpSuggestion{
			Title:          "Unterminated quoted label",
			Explanation:    "A label opened with a double quote but did not close on the same line. Mermaid labels and edge text require balanced quotes.",
			WrongExample:   "flowchart TD\n  A[\"Start] --> B\n  A -->|\"Yes| B",
			CorrectExample: "flowchart TD\n  A[\"Start\"] --> B\n  A -->|\"Yes\"| B",
			DocLink:        "#common-mistakes",
			FixAction:      "Close each opening double quote in node labels and edge text, keeping escaped quotes as \\\" when needed",
		}
	}
	if signals.hasUnquotedHTMLLabelMarkup {
		return &helpSuggestion{
			Title:          "Quote labels containing HTML-like markup",
			Explanation:    "Flowchart node labels that include markup such as <br> or <br/> should be wrapped in quotes inside brackets/braces.",
			WrongExample:   "flowchart TD\n  C2{Has it been<br/>~15 days?}",
			CorrectExample: "flowchart TD\n  C2{\"Has it been<br/>~15 days?\"}",
			DocLink:        "#common-mistakes",
			FixAction:      "Wrap the full label text containing <...> in quotes (for example C2{\"Has it been<br/>~15 days?\"})",
		}
	}

	if signals.hasStateDiagramKeyword && signals.stateSyntaxErrorMentioned {
		return &helpSuggestion{
			Title:          "State diagram variant mismatch",
			Explanation:    "Your parser error points to state syntax. Migrate to `stateDiagram-v2` and standard Mermaid state transitions.",
			WrongExample:   "stateDiagram\n  state idle",
			CorrectExample: "stateDiagram-v2\n  [*] --> Idle",
			DocLink:        "#diagram-types",
			FixAction:      "Switch to `stateDiagram-v2` style syntax for state diagrams",
		}
	}

	if signals.firstLineTypoCanonical != "" {
		return &helpSuggestion{
			Title:          "Diagram type header typo on line 1",
			Explanation:    fmt.Sprintf("The first-line Mermaid diagram type is malformed. Use the canonical keyword `%s`.", signals.firstLineTypoCanonical),
			WrongExample:   signals.firstLineTypoOriginal + "\n  A --> B",
			CorrectExample: signals.firstLineTypoCanonical + "\n  A --> B",
			DocLink:        "#diagram-types",
			FixAction:      fmt.Sprintf("On line 1, replace `%s` with `%s`.", signals.firstLineTypoOriginal, signals.firstLineTypoCanonical),
		}
	}

	if signals.unsupportedDiagramKeyword == "gantt" {
		return &helpSuggestion{
			Title:          "Unsupported Mermaid diagram type: gantt",
			Explanation:    "The parser currently does not support Mermaid `gantt` diagrams in merm8. Convert this into a supported type such as `flowchart` (for dependencies) or `sequenceDiagram` (for timeline interactions).",
			WrongExample:   "gantt\n  title Release Plan\n  section Build\n  Ship :done, 2026-01-01, 7d",
			CorrectExample: "flowchart TD\n  Plan --> Build\n  Build --> Ship",
			DocLink:        "#diagram-types",
			FixAction:      "Replace the first-line `gantt` keyword with a supported Mermaid type (`flowchart` or `sequenceDiagram`) and rewrite the body accordingly",
		}
	}

	if signals.unsupportedDiagramKeyword == "pie" {
		return &helpSuggestion{
			Title:          "Unsupported Mermaid diagram type: pie",
			Explanation:    "The parser currently does not support Mermaid `pie` diagrams in merm8. Use a supported substitute such as `flowchart` (or `sequenceDiagram` for interaction-focused narratives).",
			WrongExample:   "pie\n  title Revenue\n  \"Product A\" : 60\n  \"Product B\" : 40",
			CorrectExample: "flowchart TD\n  Revenue --> ProductA\n  Revenue --> ProductB",
			DocLink:        "#diagram-types",
			FixAction:      "Replace the first-line `pie` keyword with a supported Mermaid type and model the same information with supported syntax",
		}
	}

	// Detect tabs instead of spaces (get the problematic line if possible)
	if signals.hasTabs {
		probableLine := "    A --> B"
		if syntaxErr.Line > 0 && syntaxErr.Line <= len(lines) {
			probableLine = lines[syntaxErr.Line-1]
		}
		// Show what it looks like with tabs (represented visually)
		wrongExample := probableLine // This line contains tabs
		correctExample := strings.ReplaceAll(probableLine, "\t", "    ")

		return &helpSuggestion{
			Title:          "Indent with spaces, not tabs",
			Explanation:    "Mermaid requires space indentation. Tabs in diagram syntax cause parse errors.",
			WrongExample:   wrongExample,
			CorrectExample: correctExample,
			DocLink:        "#indentation",
			FixAction:      "Replace all tab characters with 4 spaces for indentation",
		}
	}

	// Detect arrow syntax issues (looking at the specific error line)
	if syntaxErr.Line > 0 && syntaxErr.Line <= len(lines) {
		probLine := lines[syntaxErr.Line-1]
		if strings.Contains(probLine, "->") && !strings.Contains(probLine, "-->") {
			return &helpSuggestion{
				Title:          "Arrow operator syntax",
				Explanation:    "Mermaid requires '-->' (double dash) for flowchart connections. Single '->' is not valid.",
				WrongExample:   "Process" + " -> Decision",
				CorrectExample: "Process" + " --> Decision",
				DocLink:        "#arrow-syntax",
				FixAction:      "Replace '->' with '-->' on line " + fmt.Sprintf("%d", syntaxErr.Line),
			}
		}
	}

	// Detect missing diagram type keyword
	if signals.missingDiagramTypeLikely && signals.firstLine != "" {
		return &helpSuggestion{
			Title:          "Missing diagram type keyword",
			Explanation:    "Every Mermaid diagram must start with a type keyword (flowchart, sequenceDiagram, etc.) on the first line.",
			WrongExample:   "A --> B\nB --> C",
			CorrectExample: "flowchart TD\n  A --> B\n  B --> C",
			DocLink:        "#diagram-types",
			FixAction:      "Add a diagram type keyword to the first line: 'flowchart TD', 'sequenceDiagram', 'classDiagram', 'erDiagram', or 'stateDiagram-v2'",
		}
	}

	return &helpSuggestion{
		Title:          "Invalid Mermaid syntax detected",
		Explanation:    genericSyntaxHintMessage(syntaxCtx),
		WrongExample:   "A -->|No Retry\nB[Start",
		CorrectExample: "flowchart TD\n  A -->|No| Retry\n  B[Start]",
		DocLink:        "#common-mistakes",
		FixAction:      genericSyntaxFixAction(syntaxCtx),
	}
}

type syntaxErrorContext struct {
	line          string
	excerpt       string
	lineNumber    int
	column        int
	parserMessage string
}

func syntaxErrorLineContext(code string, syntaxErr *parser.SyntaxError) syntaxErrorContext {
	if syntaxErr == nil {
		return syntaxErrorContext{}
	}

	ctx := syntaxErrorContext{lineNumber: syntaxErr.Line, parserMessage: syntaxErr.Message}
	lines := strings.Split(code, "\n")
	if syntaxErr.Line <= 0 || syntaxErr.Line > len(lines) {
		return ctx
	}

	line := lines[syntaxErr.Line-1]
	ctx.line = line
	runes := []rune(line)

	col := syntaxErr.Column
	if col <= 0 {
		col = 1
	}
	if len(runes) == 0 {
		return ctx
	}
	ctx.column = col
	if col > len(runes) {
		col = len(runes)
	}
	ctx.column = col

	if len(runes) <= 80 {
		ctx.excerpt = line
		return ctx
	}

	pointerIndex := col - 1
	if pointerIndex < 0 {
		pointerIndex = 0
	}
	if pointerIndex >= len(runes) {
		pointerIndex = len(runes) - 1
	}

	start := pointerIndex - 30
	if start < 0 {
		start = 0
	}
	end := pointerIndex + 30
	if end > len(runes) {
		end = len(runes)
	}

	prefix := ""
	if start > 0 {
		prefix = "…"
	}
	suffix := ""
	if end < len(runes) {
		suffix = "…"
	}
	ctx.excerpt = prefix + string(runes[start:end]) + suffix

	return ctx
}

func classifySyntaxErrorMessageFallback(message string) string {
	msg := strings.ToLower(message)
	if msg == "" {
		return ""
	}

	switch {
	case strings.Contains(msg, "brkt"), strings.Contains(msg, "bracket"), strings.Contains(msg, "unexpected ]"), strings.Contains(msg, "unexpected ["):
		return "The parser token suggests a bracket mismatch; verify [] and () pairs in labels and shapes."
	case strings.Contains(msg, "unexpected <"), strings.Contains(msg, "unexpected '<'"), strings.Contains(msg, "expecting '<'"), strings.Contains(msg, "unexpected token '<'"):
		return "The parser flagged '<'; wrap HTML-like label text (for example <br/>) in quotes or remove raw markup."
	case strings.Contains(msg, "unexpected >"), strings.Contains(msg, "unexpected '>'"), strings.Contains(msg, "expecting '>'"), strings.Contains(msg, "unexpected token '>'"):
		return "The parser flagged '>'; verify arrow operators (`-->`, `==>`) and close any angle-bracket markup."
	case strings.Contains(msg, "unexpected {"), strings.Contains(msg, "unexpected }"), strings.Contains(msg, "expecting '{'"), strings.Contains(msg, "expecting '}'"):
		return "The parser token suggests unmatched braces; ensure each '{' and '}' pair is balanced around decision nodes/blocks."
	case strings.Contains(msg, "unexpected )"), strings.Contains(msg, "unexpected ("), strings.Contains(msg, "expecting ')'"), strings.Contains(msg, "expecting '('"):
		return "The parser token suggests parenthesis imbalance; confirm shape delimiters are complete."
	case strings.Contains(msg, "unexpected |"), strings.Contains(msg, "expecting '|'"):
		return "The parser token suggests edge-label pipe imbalance; each edge label should use both pipes (`|label|`)."
	default:
		return ""
	}
}

func genericSyntaxHintMessage(ctx syntaxErrorContext) string {
	message := "Check for incomplete edge definitions, unclosed |label|, and unmatched brackets."
	tokenAware := classifySyntaxErrorMessageFallback(ctx.parserMessage)
	if tokenAware != "" {
		message = message + " " + tokenAware
	}
	if ctx.lineNumber <= 0 || ctx.column <= 0 {
		return message
	}
	if ctx.excerpt != "" {
		return fmt.Sprintf("%s Reported location: line %d, column %d near `%s`.", message, ctx.lineNumber, ctx.column, ctx.excerpt)
	}
	return fmt.Sprintf("%s Reported location: line %d, column %d.", message, ctx.lineNumber, ctx.column)
}

func genericSyntaxFixAction(ctx syntaxErrorContext) string {
	message := "Review the line near the reported syntax-error and correct edge operators, delimiters, and required diagram keywords."
	if tokenAware := classifySyntaxErrorMessageFallback(ctx.parserMessage); tokenAware != "" {
		message = message + " " + tokenAware
	}
	if ctx.lineNumber <= 0 || ctx.column <= 0 {
		return message
	}
	if ctx.excerpt != "" {
		return fmt.Sprintf("%s Check near column %d on line %d (`%s`).", message, ctx.column, ctx.lineNumber, ctx.excerpt)
	}
	return fmt.Sprintf("%s Check near column %d on line %d.", message, ctx.column, ctx.lineNumber)
}

// isDiagramTypeKeyword checks if a line starts with a valid diagram type keyword.
func isDiagramTypeKeyword(line string) bool {
	keywords := []string{"flowchart", "graph", "sequenceDiagram", "classDiagram", "erDiagram", "stateDiagram"}
	for _, kw := range keywords {
		if strings.HasPrefix(strings.TrimSpace(line), kw) {
			return true
		}
	}
	return false
}

// helpForConfigError generates structured remediation guidance for config errors.
func helpForConfigError(validErr *validationError) *helpSuggestion {
	switch validErr.Code {
	case "unknown_rule":
		return &helpSuggestion{
			Title:          "Unknown rule in config",
			Explanation:    "The rule name you specified is not recognized. Each rule requires a valid rule ID. Built-in rules can be referenced as bare IDs (e.g. max-fanout) or with the core/ namespace (e.g. core/max-fanout).",
			WrongExample:   `"rules": {"max-fanout": {}}`,
			CorrectExample: `"rules": {"core/max-fanout": {"limit": 3}}`,
			FixAction:      "Use GET /v1/rules to discover available rule IDs",
		}
	case "invalid_option":
		if strings.Contains(validErr.Message, "config must be object") {
			return &helpSuggestion{
				Title:          "Config must be an object",
				Explanation:    "The config parameter should be a JSON object, not a string, array, or primitive value.",
				WrongExample:   `"config": "invalid"`,
				CorrectExample: `"config": {"schema-version": "v1", "rules": {"max-fanout": {"limit": 3}}}`,
				FixAction:      "Ensure config is a JSON object (wrapped in {}) and contains schema-version and rules properties",
			}
		}
	}
	return nil
}

func writeConfigValidationError(w http.ResponseWriter, configValidationErr *validationError) {
	details := map[string]any{}
	if configValidationErr.Path != "" {
		details["path"] = configValidationErr.Path
	}
	if len(configValidationErr.Supported) > 0 {
		details["supported"] = configValidationErr.Supported
	}
	if configValidationErr.Hint != "" {
		details["hint"] = configValidationErr.Hint
	}
	if len(details) == 0 {
		details = nil
	}

	writeJSON(w, http.StatusBadRequest, analyzeResponse{
		Valid: false,
		Hints: hintsForConfigValidationError(configValidationErr),
		Error: &apiErrorDetails{
			Code:    configValidationErr.Code,
			Message: configValidationErr.Message,
			Details: details,
		},
		HelpSuggestion: helpForConfigError(configValidationErr),
		LintSupported:  false,
		SyntaxError:    nil,
		Issues:         []model.Issue{},
		Metrics:        defaultMetrics(model.DiagramTypeUnknown),
	})
}

// computeMetrics derives aggregate metrics from the diagram.
func computeMetrics(d *model.Diagram, issues []model.Issue) *metricsResponse {
	fanout := make(map[string]int)
	fanin := make(map[string]int)
	for _, e := range d.Edges {
		fanout[e.From]++
		fanin[e.To]++
	}
	maxFanout := 0
	for _, v := range fanout {
		if v > maxFanout {
			maxFanout = v
		}
	}
	maxFanin := 0
	for _, v := range fanin {
		if v > maxFanin {
			maxFanin = v
		}
	}

	duplicateNodeIDs := make(map[string]struct{}, len(d.Nodes)+len(d.DuplicateNodeIDs))
	nodeOccurrences := make(map[string]int, len(d.Nodes))
	for _, n := range d.Nodes {
		nodeOccurrences[n.ID]++
		if nodeOccurrences[n.ID] > 1 {
			duplicateNodeIDs[n.ID] = struct{}{}
		}
	}
	for _, nodeID := range d.DuplicateNodeIDs {
		duplicateNodeIDs[nodeID] = struct{}{}
	}
	duplicateNodeCount := len(duplicateNodeIDs)

	connected := make(map[string]bool, len(d.Nodes))
	for _, e := range d.Edges {
		connected[e.From] = true
		connected[e.To] = true
	}
	disconnectedNodeIDs := make(map[string]struct{}, len(d.Nodes)+len(d.DisconnectedNodeIDs))
	for _, n := range d.Nodes {
		if !connected[n.ID] {
			disconnectedNodeIDs[n.ID] = struct{}{}
		}
	}
	for _, nodeID := range d.DisconnectedNodeIDs {
		if connected[nodeID] {
			continue
		}
		disconnectedNodeIDs[nodeID] = struct{}{}
	}
	disconnectedNodeCount := len(disconnectedNodeIDs)

	issueCounts := &issueCountsResponse{
		BySeverity: map[string]int{},
		ByRule:     map[string]int{},
	}
	for _, issue := range issues {
		issueCounts.BySeverity[issue.Severity]++
		issueCounts.ByRule[issue.RuleID]++
	}

	return &metricsResponse{
		NodeCount:             len(d.Nodes),
		EdgeCount:             len(d.Edges),
		DisconnectedNodeCount: disconnectedNodeCount,
		DuplicateNodeCount:    duplicateNodeCount,
		MaxFanin:              maxFanin,
		MaxFanout:             maxFanout,
		DiagramType:           d.Type,
		Direction:             d.Direction,
		IssueCounts:           issueCounts,
	}
}

// zeroMetrics returns metrics with all counts set to zero, used for unsupported diagram types.
func zeroMetrics(diagramType model.DiagramType) *metricsResponse {
	return &metricsResponse{
		NodeCount:             0,
		EdgeCount:             0,
		DisconnectedNodeCount: 0,
		DuplicateNodeCount:    0,
		MaxFanin:              0,
		MaxFanout:             0,
		DiagramType:           diagramType,
		Direction:             "",
		IssueCounts:           &issueCountsResponse{BySeverity: map[string]int{}, ByRule: map[string]int{}},
	}
}

// ServeSpec serves the OpenAPI specification as JSON.
func (h *Handler) ServeSpec(w http.ResponseWriter, r *http.Request) {
	serveCacheableAsset(w, r, "application/json", openAPISpecPayload(), "public, max-age=3600")
}

// ServeSwagger serves the Swagger UI HTML page.
func (h *Handler) ServeSwagger(w http.ResponseWriter, r *http.Request) {
	serveCacheableAsset(w, r, "text/html; charset=utf-8", swaggerHTML, "public, max-age=3600")
}

// ServeSwaggerTesterJS serves the interactive tester's reusable browser UI components.
func (h *Handler) ServeSwaggerTesterJS(w http.ResponseWriter, r *http.Request) {
	serveCacheableAsset(w, r, "text/javascript; charset=utf-8", swaggerTesterJS, "public, max-age=3600")
}

var cachedOpenAPISpec = struct {
	sync.Mutex
	data map[string][]byte
}{data: make(map[string][]byte)}

func openAPISpecPayload() []byte {
	cacheKey := fmt.Sprintf("%p|%s", openapi, strings.TrimSpace(os.Getenv("MERM8_API_URL")))
	cachedOpenAPISpec.Lock()
	defer cachedOpenAPISpec.Unlock()
	if data, ok := cachedOpenAPISpec.data[cacheKey]; ok {
		return data
	}
	data, _ := json.MarshalIndent(OpenAPISpec(), "", "  ")
	if len(cachedOpenAPISpec.data) >= 4 {
		cachedOpenAPISpec.data = make(map[string][]byte)
	}
	cachedOpenAPISpec.data[cacheKey] = data
	return data
}

func serveCacheableAsset(w http.ResponseWriter, r *http.Request, contentType string, data []byte, cacheControl string) {
	digest := sha256.Sum256(data)
	etag := fmt.Sprintf(`"%x"`, digest)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", cacheControl)
	w.Header().Set("ETag", etag)
	for _, candidate := range strings.Split(r.Header.Get("If-None-Match"), ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == etag || candidate == "*" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	_, _ = w.Write(data)
}

// ServeBenchmark serves a benchmark HTML asset from disk.
func (h *Handler) ServeBenchmark(w http.ResponseWriter, r *http.Request) {
	benchmarkPath := strings.TrimSpace(os.Getenv(benchmarkHTMLPathEnvVar))
	if benchmarkPath == "" {
		benchmarkPath = defaultBenchmarkHTMLPath
	}

	content, err := os.ReadFile(benchmarkPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeJSON(w, http.StatusNotFound, map[string]string{
				"error": fmt.Sprintf("benchmark file not found at %q", benchmarkPath),
			})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{
			"error": "failed to read benchmark file",
		})
		return
	}

	status := benchmarkStatusGenerated
	if strings.Contains(string(content), benchmarkPlaceholderSignature) {
		status = benchmarkStatusPlaceholder
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set(benchmarkStatusHeader, status)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(content)
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeSARIF(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/sarif+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func setServerBusyRetryAfterHeader(w http.ResponseWriter) {
	w.Header().Set("Retry-After", strconv.Itoa(serverBusyRetryAfterSeconds))
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeErrorWithDetails(w, status, code, message, nil)
}

func writeErrorWithDetails(w http.ResponseWriter, status int, code, message string, details map[string]any) {
	writeJSON(w, status, analyzeResponse{
		Valid:         false,
		LintSupported: false,
		RequestID:     "",
		Timestamp:     0,
		SyntaxError:   nil,
		Issues:        []model.Issue{},
		Metrics:       defaultMetrics(model.DiagramTypeUnknown),
		Error: &apiErrorDetails{
			Code:    code,
			Message: message,
			Details: details,
		},
	})
}

// writeErrorWithDetailsAndContext includes request ID and timestamp in error responses
func writeErrorWithDetailsAndContext(w http.ResponseWriter, r *http.Request, status int, code, message string, details map[string]any) {
	writeJSON(w, status, analyzeResponse{
		Valid:         false,
		LintSupported: false,
		RequestID:     RequestIDFromContext(r.Context()),
		Timestamp:     time.Now().UnixMilli(),
		SyntaxError:   nil,
		Issues:        []model.Issue{},
		Metrics:       defaultMetrics(model.DiagramTypeUnknown),
		Error: &apiErrorDetails{
			Code:    code,
			Message: message,
			Details: details,
		},
	})
}

func (h *Handler) parseWithRequestSettings(req analyzeRequest, normalizedCfg rules.Config) (*model.Diagram, *parser.SyntaxError, error) {
	needSourceEnhancement := requiresSourceEnhancement(normalizedCfg)
	hasOverride := req.Parser != nil && (req.Parser.TimeoutSeconds != nil || req.Parser.MaxOldSpaceMB != nil)
	parserWithConfig, supportsConfig := h.parser.(ParserWithConfig)

	if hasOverride && !supportsConfig {
		return nil, nil, fmt.Errorf("%w: per-request parser settings are unsupported by the configured parser", errInvalidRequest)
	}

	cfg := parser.DefaultConfig().EffectiveConfig()
	if configProvider, ok := h.parser.(ParserConfigProvider); ok {
		cfg = configProvider.ParserConfig().EffectiveConfig()
	}

	minTimeout, maxTimeout, minMem, maxMem := parser.LimitBounds()
	if req.Parser != nil {
		if req.Parser.TimeoutSeconds != nil {
			// Validate timeout is in allowed range
			if *req.Parser.TimeoutSeconds < int(minTimeout.Seconds()) || *req.Parser.TimeoutSeconds > int(maxTimeout.Seconds()) {
				return nil, nil, fmt.Errorf("%w: parser.timeout_seconds must be an integer between %d and %d seconds; got %d", errInvalidRequest, int(minTimeout.Seconds()), int(maxTimeout.Seconds()), *req.Parser.TimeoutSeconds)
			}
			cfg.Timeout = time.Duration(*req.Parser.TimeoutSeconds) * time.Second
		}
		if req.Parser.MaxOldSpaceMB != nil {
			// Validate memory limit is in allowed range
			if *req.Parser.MaxOldSpaceMB < minMem || *req.Parser.MaxOldSpaceMB > maxMem {
				return nil, nil, fmt.Errorf("%w: parser.max_old_space_mb must be an integer between %d and %d MiB; got %d", errInvalidRequest, minMem, maxMem, *req.Parser.MaxOldSpaceMB)
			}
			cfg.NodeMaxOldSpaceMB = *req.Parser.MaxOldSpaceMB
		}
	}

	cfg.NeedSourceEnhancement = needSourceEnhancement

	if supportsConfig {
		return parserWithConfig.ParseWithConfig(req.Code, cfg)
	}

	// Fallback to default parser if per-request config is not supported
	return h.parser.Parse(req.Code)
}

func requiresSourceEnhancement(cfg rules.Config) bool {
	for _, ruleID := range []string{"no-disconnected-nodes", "no-duplicate-node-ids"} {
		if rules.RuleEnabled(ruleID, cfg) {
			return true
		}
	}
	return false
}

func writeParserFailure(w http.ResponseWriter, ctx context.Context, logger Logger, err error) {
	requestID := RequestIDFromContext(ctx)
	logger = normalizeLogger(logger)
	details := parserErrorDetails(err)
	switch details.code {
	case "parser_timeout":
		logger.Error("write parser failure response", "request_id", requestID, "parser_outcome", telemetry.OutcomeParserTimeout, "error", err.Error())
	case "parser_memory_limit":
		logger.Error("write parser failure response", "request_id", requestID, "parser_outcome", telemetry.OutcomeParserSubprocessErr, "error", err.Error())
	case "parser_subprocess_error":
		logger.Error("write parser failure response", "request_id", requestID, "parser_outcome", telemetry.OutcomeParserSubprocessErr, "error", err.Error())
	case "parser_decode_error":
		logger.Error("write parser failure response", "request_id", requestID, "parser_outcome", telemetry.OutcomeParserDecodeErr, "error", err.Error())
	case "parser_contract_violation":
		logger.Error("write parser failure response", "request_id", requestID, "parser_outcome", telemetry.OutcomeParserContractErr, "error", err.Error())
	default:
		logger.Error("write parser failure response", "request_id", requestID, "parser_outcome", telemetry.OutcomeInternalError, "error", err.Error())
	}
	writeJSON(w, details.statusCode, analyzeResponse{
		Valid:         false,
		LintSupported: false,
		RequestID:     requestID,
		Timestamp:     time.Now().UnixMilli(),
		SyntaxError:   nil,
		Issues:        []model.Issue{},
		Metrics:       defaultMetrics(model.DiagramTypeUnknown),
		Error: &apiErrorDetails{
			Code:    details.code,
			Message: details.message,
			Details: details.details,
		},
	})
}

func parserFailureOutcome(err error) string {
	switch {
	case errors.Is(err, parser.ErrTimeout), errors.Is(err, context.DeadlineExceeded):
		return telemetry.OutcomeParserTimeout
	case errors.Is(err, parser.ErrSubprocess), errors.Is(err, parser.ErrMemoryLimit):
		return telemetry.OutcomeParserSubprocessErr
	case errors.Is(err, parser.ErrDecode):
		return telemetry.OutcomeParserDecodeErr
	case errors.Is(err, parser.ErrContract):
		return telemetry.OutcomeParserContractErr
	default:
		return telemetry.OutcomeInternalError
	}
}

type parserFailureDetail struct {
	statusCode int
	code       string
	message    string
	details    map[string]any
}

// parserFailureDetails returns HTTP status code, error code, and error message
// for a given parser error.
func parserFailureDetails(err error) (statusCode int, errorCode, errorMsg string) {
	details := parserErrorDetails(err)
	return details.statusCode, details.code, details.message
}

func parserErrorDetails(err error) parserFailureDetail {
	failure := parserFailureDetail{statusCode: http.StatusInternalServerError, code: "internal_error", message: "internal server error"}
	switch {
	case errors.Is(err, parser.ErrTimeout), errors.Is(err, context.DeadlineExceeded):
		failure = parserFailureDetail{statusCode: http.StatusGatewayTimeout, code: "parser_timeout", message: "parser timed out while validating Mermaid code"}
	case errors.Is(err, parser.ErrMemoryLimit):
		failure = parserFailureDetail{statusCode: http.StatusInternalServerError, code: "parser_memory_limit", message: "parser exceeded memory limit while validating Mermaid code"}
	case errors.Is(err, parser.ErrSubprocess):
		failure = parserFailureDetail{statusCode: http.StatusInternalServerError, code: "parser_subprocess_error", message: "parser subprocess failed"}
	case errors.Is(err, parser.ErrDecode):
		failure = parserFailureDetail{statusCode: http.StatusInternalServerError, code: "parser_decode_error", message: "parser returned malformed output"}
	case errors.Is(err, parser.ErrContract):
		failure = parserFailureDetail{statusCode: http.StatusInternalServerError, code: "parser_contract_violation", message: "parser response violated service contract"}
	case errors.Is(err, errParserUnavailable):
		failure = parserFailureDetail{
			statusCode: http.StatusInternalServerError,
			code:       "internal_error",
			message:    "parser dependency unavailable",
			details:    map[string]any{"dependency": "parser"},
		}
	}
	if meta, ok := parser.MetadataFromError(err); ok {
		info := map[string]any{}
		if meta.Suggestion != "" {
			info["suggestion"] = meta.Suggestion
		}
		if meta.Limit != "" {
			info["limit"] = meta.Limit
		}
		if meta.ObservedSizeByte > 0 {
			info["observed_size"] = meta.ObservedSizeByte
		}
		if len(info) > 0 {
			failure.details = info
		}
	}
	return failure
}
