package apperr

import "fmt"

// Version and contract constants.
const (
	AppName         = "starcomfyctl"
	ContractVersion = "1.0"
	SchemaVersion   = 1
)

// AppVersion is the CLI release version (overridable via -ldflags "-X starcomfyctl/internal/apperr.AppVersion=...").
var AppVersion = "0.1.0"

// Exit codes defined by CLI Contract 1.0 section 6.3.
const (
	ExitOK           = 0
	ExitInternal     = 1
	ExitInput        = 2
	ExitConfig       = 3
	ExitWorkflow     = 4
	ExitBackend      = 5
	ExitNotReady     = 6
	ExitExecFailed   = 7
	ExitReconcile    = 8
	ExitStorage      = 9
	ExitInterrupted  = 130
)

// Error codes defined by CLI Contract 1.0 section 6.3.
const (
	CodeInternalError         = "INTERNAL_ERROR"
	CodeInvalidArgument       = "INVALID_ARGUMENT"
	CodeInvalidImage          = "INVALID_IMAGE"
	CodePathDenied            = "PATH_DENIED"
	CodeConfigInvalid         = "CONFIG_INVALID"
	CodeProfileNotFound       = "PROFILE_NOT_FOUND"
	CodeAuthRequired          = "AUTH_REQUIRED"
	CodeTargetChanged         = "TARGET_CHANGED"
	CodeWorkflowInvalid       = "WORKFLOW_INVALID"
	CodeModelMissing          = "MODEL_MISSING"
	CodeGPUSelectionRequired  = "GPU_SELECTION_REQUIRED"
	CodeUnsupportedCapability = "UNSUPPORTED_CAPABILITY"
	CodeBackendUnavailable    = "BACKEND_UNAVAILABLE"
	CodeReadFailed            = "READ_FAILED"
	CodeWaitTimeout           = "WAIT_TIMEOUT"
	CodeNotReady              = "NOT_READY"
	CodeNoOutput              = "NO_OUTPUT"
	CodeSubmissionRejected    = "SUBMISSION_REJECTED"
	CodeExecutionFailed       = "EXECUTION_FAILED"
	CodeSubmissionUnknown     = "SUBMISSION_UNKNOWN"
	CodeRequestConflict       = "REQUEST_CONFLICT"
	CodeJobUnknown            = "JOB_UNKNOWN"
	CodeJobNotFound           = "JOB_NOT_FOUND"
	CodeStoreError            = "STORE_ERROR"
	CodeOutputConflict        = "OUTPUT_CONFLICT"
	CodeIntegrityError        = "INTEGRITY_ERROR"
	CodeInterrupted           = "INTERRUPTED"
)

// Next actions defined by CLI Contract 1.0 sections 6.2 & 6.3.
const (
	ActionRunNotebook    = "RUN_NOTEBOOK"
	ActionCheckStatus    = "CHECK_STATUS"
	ActionFetch          = "FETCH"
	ActionInspectOutput  = "INSPECT_OUTPUT"
	ActionInspectFailure = "INSPECT_FAILURE"
	ActionReconcile      = "RECONCILE"
	ActionFixInput       = "FIX_INPUT"
	ActionCheckConfig    = "CHECK_CONFIG"
	ActionCheckWorkflow  = "CHECK_WORKFLOW"
	ActionCheckConn      = "CHECK_CONNECTION"
	ActionCheckStorage   = "CHECK_STORAGE"
)

// Warning codes.
const (
	WarnRequestReused = "REQUEST_REUSED"
	WarnNoOutput      = "NO_OUTPUT"
)

// Error represents a structured CLI Contract 1.0 error.
type Error struct {
	ExitCode   int
	Code       string
	Message    string
	NextAction string
	Retryable  bool
	JobID      *string
	Details    map[string]any
	Cause      error
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.JobID != nil && *e.JobID != "" {
		return fmt.Sprintf("%s (%s): %s", e.Code, *e.JobID, e.Message)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// WithJobID attaches a local job_id to the error.
func (e *Error) WithJobID(jobID string) *Error {
	if jobID == "" {
		return e
	}
	cp := *e
	id := jobID
	cp.JobID = &id
	return &cp
}

// WithDetails attaches sanitized diagnostic details to the error.
func (e *Error) WithDetails(details map[string]any) *Error {
	cp := *e
	cp.Details = details
	return &cp
}

// WithCause attaches an underlying cause without exposing raw secrets in Message.
func (e *Error) WithCause(err error) *Error {
	cp := *e
	cp.Cause = err
	return &cp
}

type codeSpec struct {
	exitCode   int
	nextAction string
}

var specs = map[string]codeSpec{
	CodeInternalError:         {ExitInternal, ActionInspectFailure},
	CodeInvalidArgument:       {ExitInput, ActionFixInput},
	CodeInvalidImage:          {ExitInput, ActionFixInput},
	CodePathDenied:            {ExitInput, ActionFixInput},
	CodeConfigInvalid:         {ExitConfig, ActionCheckConfig},
	CodeProfileNotFound:       {ExitConfig, ActionCheckConfig},
	CodeAuthRequired:          {ExitConfig, ActionCheckConfig},
	CodeTargetChanged:         {ExitConfig, ActionCheckConfig},
	CodeWorkflowInvalid:       {ExitWorkflow, ActionCheckWorkflow},
	CodeModelMissing:          {ExitWorkflow, ActionCheckWorkflow},
	CodeGPUSelectionRequired:  {ExitWorkflow, ActionCheckWorkflow},
	CodeUnsupportedCapability: {ExitWorkflow, ActionCheckWorkflow},
	CodeBackendUnavailable:    {ExitBackend, ActionCheckConn},
	CodeReadFailed:            {ExitBackend, ActionCheckConn},
	CodeWaitTimeout:           {ExitNotReady, ActionCheckStatus},
	CodeNotReady:              {ExitNotReady, ActionCheckStatus},
	CodeNoOutput:              {ExitNotReady, ActionInspectOutput},
	CodeSubmissionRejected:    {ExitExecFailed, ActionInspectFailure},
	CodeExecutionFailed:       {ExitExecFailed, ActionInspectFailure},
	CodeSubmissionUnknown:     {ExitReconcile, ActionReconcile},
	CodeRequestConflict:       {ExitReconcile, ActionReconcile},
	CodeJobUnknown:            {ExitReconcile, ActionReconcile},
	CodeJobNotFound:           {ExitStorage, ActionCheckStorage},
	CodeStoreError:            {ExitStorage, ActionCheckStorage},
	CodeOutputConflict:        {ExitStorage, ActionCheckStorage},
	CodeIntegrityError:        {ExitStorage, ActionCheckStorage},
	CodeInterrupted:           {ExitInterrupted, ActionCheckStatus},
}

// New constructs a non-retryable contract error for the given code.
func New(code, message string) *Error {
	spec, ok := specs[code]
	if !ok {
		spec = codeSpec{ExitInternal, ActionInspectFailure}
		code = CodeInternalError
	}
	retryable := code == CodeWaitTimeout || code == CodeNotReady
	return &Error{
		ExitCode:   spec.exitCode,
		Code:       code,
		Message:    message,
		NextAction: spec.nextAction,
		Retryable:  retryable,
	}
}

// NewRetryableRead constructs a retryable read-only error (only valid for safe read-only queries).
func NewRetryableRead(code, message string) *Error {
	err := New(code, message)
	if code == CodeBackendUnavailable || code == CodeReadFailed || code == CodeWaitTimeout || code == CodeNotReady {
		err.Retryable = true
	}
	return err
}

// As extracts an *Error or wraps unexpected errors as INTERNAL_ERROR.
func As(err error) *Error {
	if err == nil {
		return nil
	}
	if ae, ok := err.(*Error); ok {
		return ae
	}
	return New(CodeInternalError, "内部未预期错误。").WithCause(err)
}
