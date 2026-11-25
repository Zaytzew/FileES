package contract

const (
	CmdRepoConflictReview     = "repo.conflicts.review"
	CapRepoConflictReview     = "repo.conflicts.review.v1"
	CmdRepoCaseRename         = "repo.conflicts.case_rename"
	CapRepoCaseRename         = "repo.conflicts.case_rename.v1"
	CapRepoReceivedCaseRename = "repo.conflicts.received_case_rename.v1"
)

// ConflictReview is a fresh inventory, not a consent or a mutation plan.
type ConflictReview struct {
	RepoID              string                `json:"repo_id"`
	Total               int                   `json:"total"`
	Conflicts           []WorkingCopyConflict `json:"conflicts"`
	CaseRenameAvailable bool                  `json:"case_rename_available,omitempty"`
	CaseRenamePending   bool                  `json:"case_rename_pending,omitempty"`
}

// A plan token authorizes only its matching apply or settle_received action.
// Discovery reads history; resume only inspects a previously recorded decision.
type CaseRenameRequest struct {
	Action  string `json:"action"`
	Path    string `json:"path,omitempty"`
	NewName string `json:"new_name,omitempty"`
	PlanID  string `json:"plan_id,omitempty"`
}

type CaseRenameResult struct {
	State        string `json:"state"` // needs_name | received | planned | completed | pending
	PlanID       string `json:"plan_id,omitempty"`
	Source       string `json:"source,omitempty"`
	Sibling      string `json:"sibling,omitempty"`
	Destination  string `json:"destination,omitempty"`
	BaseRevision int64  `json:"base_revision,omitempty"`
}

type WorkingCopyConflict struct {
	Path        string `json:"path"`
	Kind        string `json:"kind"` // text | property | tree | mixed | unknown
	CaseSibling string `json:"case_sibling,omitempty"`
}
