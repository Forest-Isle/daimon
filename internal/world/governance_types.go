package world

import (
	"context"
	"fmt"
	"strings"
)

// Owner is an exact durable-data partition. Principal is the caller identity
// used to evaluate visibility across session, user, and global partitions.
type Owner struct {
	Scope     MemoryScope `json:"scope"`
	UserID    string      `json:"user_id,omitempty"`
	SessionID string      `json:"session_id,omitempty"`
}

func (o Owner) Key() string {
	return string(o.Scope) + "\x00" + strings.TrimSpace(o.UserID) + "\x00" + strings.TrimSpace(o.SessionID)
}

func (o Owner) Normalize() (Owner, error) {
	o.UserID = strings.TrimSpace(o.UserID)
	o.SessionID = strings.TrimSpace(o.SessionID)
	if o.Scope == "" {
		switch {
		case o.SessionID != "":
			o.Scope = MemoryScopeSession
		case o.UserID != "":
			o.Scope = MemoryScopeUser
		default:
			o.Scope = MemoryScopeGlobal
		}
	}
	switch o.Scope {
	case MemoryScopeSession:
		if o.SessionID == "" {
			return Owner{}, fmt.Errorf("session owner requires session_id")
		}
	case MemoryScopeUser:
		o.SessionID = ""
	case MemoryScopeGlobal:
		o.UserID, o.SessionID = "", ""
	default:
		return Owner{}, fmt.Errorf("invalid owner scope %q", o.Scope)
	}
	return o, nil
}

type Principal struct {
	UserID    string
	SessionID string
}

func (p Principal) Authenticated() bool { return strings.TrimSpace(p.UserID) != "" }

// MemoryOwner is kept as a compatibility name for callers that predate the
// governance layer. A principal describes who is asking; Owner describes the
// exact partition that owns a durable record.
type MemoryOwner = Principal

type principalContextKey struct{}

// DataAccess carries the purpose and privilege of one durable-data operation.
// AllOwners is intentionally accepted only for maintenance/admin operations;
// ordinary read paths cannot acquire a cross-owner view by toggling a query
// boolean.
type DataAccess struct {
	Principal     Principal
	Use           DataUse
	IncludeSecret bool
	AllOwners     bool
}

type dataAccessContextKey struct{}

func WithPrincipal(ctx context.Context, principal Principal) context.Context {
	principal.UserID = strings.TrimSpace(principal.UserID)
	principal.SessionID = strings.TrimSpace(principal.SessionID)
	return context.WithValue(ctx, principalContextKey{}, principal)
}

func PrincipalFromContext(ctx context.Context) Principal {
	if access, ok := ctx.Value(dataAccessContextKey{}).(DataAccess); ok {
		return access.Principal
	}
	principal, _ := ctx.Value(principalContextKey{}).(Principal)
	return principal
}

func WithMemoryOwner(ctx context.Context, owner MemoryOwner) context.Context {
	return WithPrincipal(ctx, owner)
}

func MemoryOwnerFromContext(ctx context.Context) MemoryOwner {
	return PrincipalFromContext(ctx)
}

func WithDataAccess(ctx context.Context, access DataAccess) context.Context {
	access.Principal.UserID = strings.TrimSpace(access.Principal.UserID)
	access.Principal.SessionID = strings.TrimSpace(access.Principal.SessionID)
	if access.Use == "" {
		access.Use = UseToolSearch
	}
	if access.AllOwners && access.Use != UseMaintenance && access.Use != UseExport {
		access.AllOwners = false
	}
	return context.WithValue(ctx, dataAccessContextKey{}, access)
}

func DataAccessFromContext(ctx context.Context, fallbackUse DataUse) DataAccess {
	if access, ok := ctx.Value(dataAccessContextKey{}).(DataAccess); ok {
		if access.Use == "" {
			access.Use = fallbackUse
		}
		if access.AllOwners && access.Use != UseMaintenance && access.Use != UseExport {
			access.AllOwners = false
		}
		return access
	}
	if principal, ok := ctx.Value(principalContextKey{}).(Principal); ok {
		return DataAccess{Principal: principal, Use: fallbackUse}
	}
	// A context with no principal is an internal/background caller. Preserve the
	// historical maintenance view for those call sites; user-facing entry points
	// bind a principal before invoking World APIs and therefore remain isolated.
	return DataAccess{Use: UseMaintenance, AllOwners: true}
}

func WithMaintenanceAccess(ctx context.Context) context.Context {
	return WithDataAccess(ctx, DataAccess{Use: UseMaintenance, AllOwners: true})
}

type ActorType string

const (
	ActorUnknown      ActorType = ""
	ActorUser         ActorType = "user"
	ActorModel        ActorType = "model"
	ActorVerifiedTool ActorType = "verified_tool"
	ActorSleep        ActorType = "sleep"
	ActorImporter     ActorType = "importer"
	ActorSystem       ActorType = "system"
	ActorAdmin        ActorType = "admin"
)

type EvidenceType string

const (
	EvidenceUserExplicit        EvidenceType = "user_explicit"
	EvidenceToolVerified        EvidenceType = "tool_verified"
	EvidenceRepeatedObservation EvidenceType = "repeated_observation"
	EvidenceExternalSource      EvidenceType = "external_source"
	EvidenceModelInference      EvidenceType = "model_inference"
	EvidenceImportedLegacy      EvidenceType = "imported_legacy"
	EvidenceSystemDerived       EvidenceType = "system_derived"
)

type ConfirmationState string

const (
	ConfirmationConfirmed ConfirmationState = "confirmed"
	ConfirmationInferred  ConfirmationState = "inferred"
	ConfirmationImported  ConfirmationState = "imported"
	ConfirmationSystem    ConfirmationState = "system"
)

type TrustLevel string

const (
	TrustUnknown       TrustLevel = "unknown"
	TrustUntrusted     TrustLevel = "untrusted"
	TrustInferred      TrustLevel = "inferred"
	TrustObserved      TrustLevel = "observed"
	TrustVerified      TrustLevel = "verified"
	TrustUserConfirmed TrustLevel = "user_confirmed"
	TrustSystem        TrustLevel = "system"
)

type ConflictState string

const (
	ConflictNone        ConflictState = "none"
	ConflictContested   ConflictState = "contested"
	ConflictNeedsReview ConflictState = "needs_review"
)

type StorageTier string

const (
	StorageHot  StorageTier = "hot"
	StorageWarm StorageTier = "warm"
	StorageCold StorageTier = "cold"
)

type DataUse string

const (
	UsePromptInjection DataUse = "prompt_injection"
	UseToolSearch      DataUse = "tool_search"
	UseEmbedding       DataUse = "embedding"
	UseRemoteLLM       DataUse = "remote_llm"
	UseLocalLLM        DataUse = "local_llm"
	UseTelemetry       DataUse = "telemetry"
	UseTraining        DataUse = "training"
	UseExport          DataUse = "export"
	UseMaintenance     DataUse = "maintenance"
)

// DataHandlingPolicy centralizes sensitivity decisions. Callers may narrow the
// result further, but must not bypass this policy with ad-hoc booleans.
type DataHandlingPolicy struct{}

func (DataHandlingPolicy) Allows(sensitivity MemorySensitivity, use DataUse, principal Principal, explicitSecret bool) bool {
	if sensitivity == "" {
		sensitivity = MemoryPublic
	}
	switch sensitivity {
	case MemoryPublic:
		return true
	case MemoryPrivate:
		if !principal.Authenticated() {
			return false
		}
		return use != UseTelemetry && use != UseTraining
	case MemorySecret:
		if !principal.Authenticated() || !explicitSecret {
			return false
		}
		switch use {
		case UseToolSearch, UseLocalLLM, UseExport:
			return true
		default:
			return false
		}
	default:
		return false
	}
}

type MemoryWriteDecision string

const (
	WriteReject              MemoryWriteDecision = "reject"
	WriteJournalOnly         MemoryWriteDecision = "journal_only"
	WriteRemember            MemoryWriteDecision = "remember"
	WriteCommitment          MemoryWriteDecision = "commitment"
	WriteRequestConfirmation MemoryWriteDecision = "request_confirmation"
)

type MemoryWriteContext struct {
	Actor              ActorType
	EvidenceType       EvidenceType
	EvidenceRef        string
	ExplicitUserIntent bool
	SourceEpisode      string
	FutureValue        float64
	Stability          float64
	ImplicitWrites     int
	ImplicitWriteLimit int
	RelatedMemoryID    string
	RelationHint       RelationType
	ExpectedRevision   int
	Reason             string
}

type memoryWriteContextKey struct{}

func WithMemoryWriteContext(ctx context.Context, write MemoryWriteContext) context.Context {
	return context.WithValue(ctx, memoryWriteContextKey{}, write)
}

func MemoryWriteContextFromContext(ctx context.Context) MemoryWriteContext {
	write, _ := ctx.Value(memoryWriteContextKey{}).(MemoryWriteContext)
	return write
}

type MemoryPolicyResult struct {
	Decision     MemoryWriteDecision
	Record       MemoryRecord
	WriteContext MemoryWriteContext
	ReasonCodes  []string
}

type MemoryWriteResult struct {
	Decision    MemoryWriteDecision `json:"decision"`
	MemoryID    string              `json:"memory_id,omitempty"`
	CandidateID string              `json:"candidate_id,omitempty"`
	Created     bool                `json:"created,omitempty"`
	ReasonCodes []string            `json:"reason_codes,omitempty"`
	Relations   []string            `json:"relations,omitempty"`
}

// EvaluateMemoryWrite is deliberately deterministic. Extraction may use an
// LLM, but an LLM cannot grant its own inference canonical-truth status.
func EvaluateMemoryWrite(record MemoryRecord, write MemoryWriteContext) MemoryPolicyResult {
	result := MemoryPolicyResult{Decision: WriteRemember, Record: record}
	if write.Actor == ActorUnknown {
		// Direct Store calls predate governance and are treated as trusted internal
		// callers. Online model writes always stamp ActorModel in OutcomeMeta.
		write.Actor = ActorSystem
	}
	if write.EvidenceType == "" {
		switch write.Actor {
		case ActorUser:
			write.EvidenceType = EvidenceUserExplicit
		case ActorVerifiedTool:
			write.EvidenceType = EvidenceToolVerified
		case ActorImporter:
			write.EvidenceType = EvidenceImportedLegacy
		case ActorSystem, ActorSleep, ActorAdmin:
			write.EvidenceType = EvidenceSystemDerived
		default:
			write.EvidenceType = EvidenceModelInference
		}
	}

	setConfidenceFloor := func(floor float64) {
		if result.Record.Confidence < floor {
			result.Record.Confidence = floor
		}
	}
	implicitBudgetExceeded := write.Actor == ActorModel && !write.ExplicitUserIntent &&
		write.ImplicitWriteLimit > 0 && write.ImplicitWrites >= write.ImplicitWriteLimit
	lowFutureValue := write.FutureValue > 0 && write.FutureValue < 0.35
	lowStability := write.Stability > 0 && write.Stability < 0.35

	switch {
	case record.Sensitivity == MemorySecret && !write.ExplicitUserIntent &&
		write.Actor != ActorUser && write.Actor != ActorAdmin && write.Actor != ActorSystem && write.Actor != ActorImporter:
		result.Decision = WriteRequestConfirmation
		result.ReasonCodes = []string{"secret_requires_explicit_consent"}
		result.Record.ConfirmationState = ConfirmationInferred
		result.Record.TrustLevel = TrustUntrusted
		result.Record.Confidence = 0.25
	case implicitBudgetExceeded:
		result.Decision = WriteJournalOnly
		result.ReasonCodes = []string{"model_inference", "implicit_write_budget_exhausted"}
		result.Record.ConfirmationState = ConfirmationInferred
		result.Record.TrustLevel = TrustInferred
		result.Record.Confidence = 0.25
	case (lowFutureValue || lowStability) && !write.ExplicitUserIntent:
		result.Decision = WriteJournalOnly
		result.ReasonCodes = []string{"low_future_value_or_stability"}
		result.Record.ConfirmationState = ConfirmationInferred
		result.Record.TrustLevel = TrustInferred
		result.Record.Confidence = 0.3
	case write.EvidenceType == EvidenceExternalSource && !write.ExplicitUserIntent:
		if record.Kind == MemoryEpisodic {
			result.Decision = WriteJournalOnly
			result.ReasonCodes = []string{"external_source", "episodic_journal_first"}
		} else {
			result.Decision = WriteRequestConfirmation
			result.ReasonCodes = []string{"external_source", "confirmation_required"}
		}
		result.Record.ConfirmationState = ConfirmationInferred
		result.Record.TrustLevel = TrustUntrusted
		result.Record.Confidence = 0.3
	case write.Actor == ActorModel && !write.ExplicitUserIntent:
		if record.Kind == MemoryEpisodic {
			result.Decision = WriteJournalOnly
			result.ReasonCodes = []string{"model_inference", "episodic_journal_first"}
		} else {
			result.Decision = WriteRequestConfirmation
			result.ReasonCodes = []string{"model_inference", "confirmation_required"}
		}
		result.Record.ConfirmationState = ConfirmationInferred
		result.Record.TrustLevel = TrustInferred
		if result.Record.Confidence == 0 || result.Record.Confidence > 0.5 {
			result.Record.Confidence = 0.35
		}
	case write.EvidenceType == EvidenceUserExplicit || write.ExplicitUserIntent:
		result.ReasonCodes = []string{"user_explicit"}
		result.Record.ConfirmationState = ConfirmationConfirmed
		result.Record.TrustLevel = TrustUserConfirmed
		setConfidenceFloor(0.95)
	case write.EvidenceType == EvidenceToolVerified:
		result.ReasonCodes = []string{"tool_verified"}
		result.Record.ConfirmationState = ConfirmationConfirmed
		result.Record.TrustLevel = TrustVerified
		setConfidenceFloor(0.95)
	case write.EvidenceType == EvidenceRepeatedObservation:
		result.ReasonCodes = []string{"repeated_observation"}
		result.Record.ConfirmationState = ConfirmationInferred
		result.Record.TrustLevel = TrustObserved
		setConfidenceFloor(0.8)
	case write.EvidenceType == EvidenceImportedLegacy:
		result.ReasonCodes = []string{"imported_legacy"}
		result.Record.ConfirmationState = ConfirmationImported
		result.Record.TrustLevel = TrustObserved
		if result.Record.Confidence == 0 || result.Record.Confidence > 0.7 {
			result.Record.Confidence = 0.7
		}
	default:
		result.ReasonCodes = []string{"trusted_system_write"}
		result.Record.ConfirmationState = ConfirmationSystem
		result.Record.TrustLevel = TrustSystem
		if result.Record.Confidence == 0 {
			result.Record.Confidence = 1
		}
	}
	result.Record.ActorType = write.Actor
	if result.Record.SourceEpisode == "" {
		result.Record.SourceEpisode = strings.TrimSpace(write.SourceEpisode)
	}
	result.WriteContext = write
	return result
}

type CandidateState string

const (
	CandidatePending     CandidateState = "pending"
	CandidateAccepted    CandidateState = "accepted"
	CandidateRejected    CandidateState = "rejected"
	CandidateJournalOnly CandidateState = "journal_only"
	CandidateExpired     CandidateState = "expired"
)

type MemoryCandidate struct {
	ID           string
	Record       MemoryRecord
	EvidenceType EvidenceType
	EvidenceRef  string
	Actor        ActorType
	Decision     CandidateState
	ReasonCodes  []string
	CreatedAt    string
	ExpiresAt    string
	DecidedAt    string
}

type MemoryEvidence struct {
	ID            string
	MemoryID      string
	EvidenceType  EvidenceType
	EvidenceRef   string
	Actor         ActorType
	SourceEpisode string
	Confidence    float64
	PayloadHash   string
	Metadata      map[string]string
	CreatedAt     string
}

type RelationType string

const (
	RelationDuplicate   RelationType = "duplicate"
	RelationSupersedes  RelationType = "supersedes"
	RelationContradicts RelationType = "contradicts"
	RelationSupports    RelationType = "supports"
	RelationCoexists    RelationType = "coexists"
	RelationUncertain   RelationType = "uncertain"
)

type MemoryRelation struct {
	ID            string
	LeftMemoryID  string
	RightMemoryID string
	RelationType  RelationType
	DecisionState string
	Confidence    float64
	Reason        string
	Evidence      map[string]string
	Model         string
	PromptVersion string
	LeftRevision  int
	RightRevision int
	CreatedAt     string
	ResolvedAt    string
}

type WorldChange struct {
	Seq           int64
	AggregateKind string
	AggregateID   string
	Owner         Owner
	ChangeKind    string
	Revision      int
	SourceEpisode string
	OccurredAt    string
}
