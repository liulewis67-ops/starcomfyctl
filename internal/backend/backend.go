package backend

import (
	"context"

	"starcomfyctl/internal/media"
	"starcomfyctl/internal/store"
	"starcomfyctl/internal/workflow"
)

// SubmitRequest carries a finalized, frozen execution plan for one-time publication to a backend.
type SubmitRequest struct {
	JobID       string
	ClientID    string
	Workflow    *workflow.Spec
	Prompt      string
	HasNegative bool
	Negative    string
	Seed        *int64
	Images      []*media.ValidatedImage
}

// SubmitReceipt describes the initial state produced by a successful Submit.
type SubmitReceipt struct {
	Status   string
	RemoteID *string
}

// Observation describes the observed state of an existing job from its backend.
type Observation struct {
	Status        string
	MediaCount    int
	FailureCode   *string
	RemoteOutputs []store.RemoteOutputRef
	Reason        string
}

// ArtifactWire matches the Contract 1.0 section 5 `Artifact` JSON object.
type ArtifactWire struct {
	Path   string `json:"path"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
	Reused bool   `json:"reused"`
}

// Backend abstracts Drive file handoff and ComfyUI native HTTP execution.
type Backend interface {
	Submit(ctx context.Context, req SubmitRequest) (SubmitReceipt, error)
	Observe(ctx context.Context, job *store.JobRecord) (Observation, error)
	Fetch(ctx context.Context, job *store.JobRecord, dstDir string, st *store.Store) ([]ArtifactWire, error)
}
