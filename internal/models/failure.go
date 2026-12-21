package models

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// FailureClass classifies whether an operation is safe to retry blindly.
type FailureClass string

const (
	ClassPermanent FailureClass = "PERMANENT" // retrying the same request cannot succeed
	ClassTransient FailureClass = "TRANSIENT" // the same request may succeed later
	ClassUnknown   FailureClass = "UNKNOWN"   // cannot be established without reconciliation
)

// FailureKind identifies the failure category for recovery decisions.
type FailureKind string

const (
	KindAuth              FailureKind = "AUTH"                 // credentials missing/invalid
	KindInvalidRequest    FailureKind = "INVALID_REQUEST"      // request itself invalid
	KindPolicy            FailureKind = "POLICY"               // policy rejection
	KindUnknownModel      FailureKind = "UNKNOWN_MODEL"        // model/endpoint not found
	KindRateLimited       FailureKind = "RATE_LIMITED"         // HTTP 429
	KindQuota             FailureKind = "QUOTA"                // quota/insufficient quota
	KindServerError       FailureKind = "SERVER_ERROR"         // 5xx provider fault
	KindProviderUnavail   FailureKind = "PROVIDER_UNAVAILABLE" // 502/503/504 gateway
	KindConnection        FailureKind = "CONNECTION"           // transport failure
	KindTimeout           FailureKind = "TIMEOUT"              // read/write deadline
	KindContextExhausted  FailureKind = "CONTEXT_EXHAUSTED"    // input context window exceeded
	KindOutputLimit       FailureKind = "OUTPUT_LIMIT"         // max output tokens reached
	KindTruncated         FailureKind = "TRUNCATED"            // response truncated by token limits
	KindMalformed         FailureKind = "MALFORMED"            // invalid provider response payload
	KindNoChoices         FailureKind = "NO_CHOICES"           // empty choices
	KindCancelled         FailureKind = "CANCELLED"            // request cancelled before dispatch
	KindCredentialMissing FailureKind = "CREDENTIAL_MISSING"
	KindUnknown           FailureKind = "UNKNOWN"
)

// Failure is a classified provider failure carrying recovery metadata. The
// Error() message preserves the pre-existing human-readable format so callers
// and tests that match substrings keep working; classification is read via
// errors.As / AsFailure.
type Failure struct {
	Class      FailureClass
	Kind       FailureKind
	Retryable  bool // safe to retry the same request without reconciliation
	StatusCode int
	RetryAfter int // seconds requested by the provider, 0 when unknown
	Provider   string
	Model      string
	Partial    string // valid content received before the failure, may be empty
	Err        error  // original error, nil when classified from HTTP status only
	msg        string
}

func (f *Failure) Error() string { return f.msg }
func (f *Failure) Unwrap() error { return f.Err }

// AsFailure returns the classified Failure carried by err, or nil.
func AsFailure(err error) *Failure {
	var f *Failure
	if errors.As(err, &f) {
		return f
	}
	return nil
}

// RetryAfterSeconds parses an HTTP Retry-After header (delta-seconds or date).
func RetryAfterSeconds(v string) int {
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && secs >= 0 {
		return secs
	}
	if t, err := http.ParseTime(strings.TrimSpace(v)); err == nil {
		d := time.Until(t)
		if d > 0 {
			return int(d.Seconds() + 0.5)
		}
		return 0
	}
	return 0
}

// classifyBody inspects a provider error body for known token-limit, rate and
// auth signals and returns an override kind ("" when none applies).
func classifyBody(excerpt string) FailureKind {
	low := strings.ToLower(excerpt)
	switch {
	case strings.Contains(low, "context_length_exceeded"),
		strings.Contains(low, "context window"),
		strings.Contains(low, "maximum context"),
		strings.Contains(low, "context length"),
		strings.Contains(low, "too large for context"):
		return KindContextExhausted
	case strings.Contains(low, "rate_limit"), strings.Contains(low, "rate limit"),
		strings.Contains(low, "requests per"):
		return KindRateLimited
	case strings.Contains(low, "insufficient_quota"), strings.Contains(low, "quota"),
		strings.Contains(low, "insufficient_balance"), strings.Contains(low, "insufficient balance"),
		strings.Contains(low, "balance"):
		return KindQuota
	case strings.Contains(low, "policy"):
		return KindPolicy
	case strings.Contains(low, "authentication"), strings.Contains(low, "invalid_api_key"),
		strings.Contains(low, "api key"), strings.Contains(low, "unauthorized"),
		strings.Contains(low, "forbidden"):
		return KindAuth
	}
	return ""
}

// classifyRequestError classifies a transport-level failure from client.Do.
func classifyRequestError(reqErr error) (FailureClass, FailureKind, bool) {
	if reqErr == nil {
		return ClassUnknown, KindUnknown, false
	}
	if errors.Is(reqErr, context.Canceled) {
		return ClassPermanent, KindCancelled, false
	}
	if errors.Is(reqErr, context.DeadlineExceeded) {
		return ClassTransient, KindTimeout, true
	}
	var ne net.Error
	if errors.As(reqErr, &ne) && ne.Timeout() {
		return ClassTransient, KindTimeout, true
	}
	var opErr *net.OpError
	if errors.As(reqErr, &opErr) {
		return ClassTransient, KindConnection, true
	}
	msg := strings.ToLower(reqErr.Error())
	switch {
	case strings.Contains(msg, "connection refused"),
		strings.Contains(msg, "connection reset"),
		strings.Contains(msg, "broken pipe"),
		strings.Contains(msg, "no such host"),
		strings.Contains(msg, "tls"),
		strings.Contains(msg, "dial tcp"):
		return ClassTransient, KindConnection, true
	case strings.Contains(msg, "timeout"), strings.Contains(msg, "deadline"):
		return ClassTransient, KindTimeout, true
	}
	return ClassTransient, KindUnknown, true
}

// classifyStatus classifies an HTTP status from the provider.
func classifyStatus(statusCode int) (FailureClass, FailureKind, bool) {
	switch statusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return ClassPermanent, KindAuth, false
	case http.StatusNotFound:
		return ClassPermanent, KindUnknownModel, false
	case http.StatusBadRequest, http.StatusMethodNotAllowed, http.StatusNotAcceptable,
		http.StatusUnprocessableEntity, http.StatusRequestEntityTooLarge, http.StatusConflict:
		return ClassPermanent, KindInvalidRequest, false
	case http.StatusPaymentRequired:
		return ClassTransient, KindQuota, false
	case http.StatusTooManyRequests:
		return ClassTransient, KindRateLimited, true
	case http.StatusRequestTimeout:
		return ClassTransient, KindTimeout, true
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return ClassTransient, KindProviderUnavail, true
	case http.StatusInternalServerError:
		return ClassTransient, KindServerError, true
	}
	if statusCode >= 500 && statusCode <= 599 {
		return ClassTransient, KindServerError, true
	}
	if statusCode >= 400 && statusCode <= 499 {
		return ClassPermanent, KindInvalidRequest, false
	}
	return ClassUnknown, KindUnknown, true
}

// providerHTTPFailure builds the classified Failure for a non-OK HTTP status.
func providerHTTPFailure(provider, model, msg string, statusCode, retryAfter int, excerpt string) *Failure {
	class, kind, retryable := classifyStatus(statusCode)
	if bodyKind := classifyBody(excerpt); bodyKind != "" {
		kind = bodyKind
		switch bodyKind {
		case KindContextExhausted, KindOutputLimit, KindTruncated:
			// context/output exhaustion needs context reconstruction or
			// continuation, not a blind retry of the same request.
			class, retryable = ClassTransient, false
		case KindPolicy, KindAuth:
			class, retryable = ClassPermanent, false
		case KindQuota:
			class, retryable = ClassTransient, false
		case KindRateLimited:
			class, retryable = ClassTransient, true
		}
	}
	return &Failure{
		Class: class, Kind: kind, Retryable: retryable,
		StatusCode: statusCode, RetryAfter: retryAfter,
		Provider: provider, Model: model, msg: msg,
	}
}

// providerRequestFailure builds the classified Failure for a transport error.
func providerRequestFailure(provider, model, msg string, reqErr error) *Failure {
	class, kind, retryable := classifyRequestError(reqErr)
	return &Failure{
		Class: class, Kind: kind, Retryable: retryable,
		StatusCode: 0, Provider: provider, Model: model,
		Err: reqErr, msg: msg,
	}
}

// unknownFailure wraps an error that could not be classified further.
func unknownFailure(provider, model, msg string, err error) *Failure {
	return &Failure{
		Class: ClassUnknown, Kind: KindUnknown, Retryable: false,
		Provider: provider, Model: model, Err: err, msg: msg,
	}
}

// credentialMissing classifies a missing provider credential: retrying the same
// request cannot succeed until a credential is provisioned.
func credentialMissing(provider, msg string) *Failure {
	return &Failure{
		Class: ClassPermanent, Kind: KindCredentialMissing, Retryable: false,
		Provider: provider, msg: msg,
	}
}

// contextExhausted classifies a request whose context already exceeds the
// model's window: recovery is context reconstruction, not a blind retry.
func contextExhausted(provider, model, msg string) *Failure {
	return &Failure{
		Class: ClassTransient, Kind: KindContextExhausted, Retryable: false,
		Provider: provider, Model: model, msg: msg,
	}
}

// noChoicesFailure classifies an empty choices array.
func noChoicesFailure(provider, model, msg string) *Failure {
	return &Failure{
		Class: ClassTransient, Kind: KindNoChoices, Retryable: true,
		Provider: provider, Model: model, msg: msg,
	}
}

// malformedFailure classifies structured output that failed to parse.
func malformedFailure(provider, model, msg string, err error) *Failure {
	return &Failure{
		Class: ClassTransient, Kind: KindMalformed, Retryable: false,
		Provider: provider, Model: model, Err: err, msg: msg,
	}
}

// truncationFailure classifies a finish_reason=length response.
func truncationFailure(provider, model string, partial string) *Failure {
	return &Failure{
		Class: ClassTransient, Kind: KindTruncated, Retryable: false,
		StatusCode: http.StatusOK, Provider: provider, Model: model,
		Partial: partial,
		msg:     fmt.Sprintf("model %s: response truncated by token limit (finish_reason=length)", model),
	}
}

// outputLimitFailure classifies max output tokens reached before the response completed.
func outputLimitFailure(provider, model string, partial string) *Failure {
	return &Failure{
		Class: ClassTransient, Kind: KindOutputLimit, Retryable: false,
		StatusCode: http.StatusOK, Provider: provider, Model: model,
		Partial: partial,
		msg:     fmt.Sprintf("model %s: maximum output tokens reached before completion", model),
	}
}

// BudgetFailure classifies a budget exhaustion: the same request must not be
// retried until budget is reconciled or authorized.
func BudgetFailure(msg string) *Failure {
	return &Failure{
		Class: ClassTransient, Kind: KindQuota, Retryable: false,
		Provider: "praxion", msg: msg,
	}
}

// permanentKinds are failures where retrying the same request cannot succeed.
var permanentKinds = map[FailureKind]bool{
	KindAuth: true, KindPolicy: true, KindInvalidRequest: true,
	KindUnknownModel: true, KindCredentialMissing: true, KindCancelled: true,
}

// nonRetryableKinds are transient failures whose recovery is not a blind retry
// of the same request: context reconstruction, continuation, correction, or
// budget reconciliation must happen first.
var nonRetryableKinds = map[FailureKind]bool{
	KindContextExhausted: true, KindOutputLimit: true, KindTruncated: true,
	KindMalformed: true, KindQuota: true, "HARNESS_CRASH": true,
}

// FailureClassOfKind maps a persisted failure kind back to its class.
func FailureClassOfKind(kind string) FailureClass {
	k := FailureKind(kind)
	if k == "" {
		return ClassTransient
	}
	if permanentKinds[k] {
		return ClassPermanent
	}
	if nonRetryableKinds[k] {
		return ClassTransient
	}
	return ClassTransient
}

// KindRetryable reports whether a failure kind permits retrying the same
// request without prior reconciliation or recovery.
func KindRetryable(kind string) bool {
	k := FailureKind(kind)
	if k == "" {
		return true
	}
	if permanentKinds[k] || nonRetryableKinds[k] {
		return false
	}
	return true
}

// missingMarkerFailure classifies a stream that ended without the final marker.
func missingMarkerFailure(provider, model string, partial string) *Failure {
	return &Failure{
		Class: ClassUnknown, Kind: KindTruncated, Retryable: false,
		StatusCode: http.StatusOK, Provider: provider, Model: model,
		Partial: partial,
		msg:     fmt.Sprintf("model %s: stream ended without final marker; completion unestablished", model),
	}
}

// seqGapFailure classifies a stream with missing or repeated sequence ids.
func seqGapFailure(provider, model string, partial string) *Failure {
	return &Failure{
		Class: ClassUnknown, Kind: KindTruncated, Retryable: false,
		StatusCode: http.StatusOK, Provider: provider, Model: model,
		Partial: partial,
		msg:     fmt.Sprintf("model %s: stream sequence gap; assembled response incomplete or unordered", model),
	}
}
