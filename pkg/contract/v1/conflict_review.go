package contract

const (
	CmdRepoConflictReview = "repo.conflicts.review"
	CapRepoConflictReview = "repo.conflicts.review.v1"
)

// ConflictReview is a fresh inventory, not a consent or a mutation plan.
type ConflictReview struct {
	RepoID    string                `json:"repo_id"`
	Total     int                   `json:"total"`
	Conflicts []WorkingCopyConflict `json:"conflicts"`
}

type WorkingCopyConflict struct {
	Path        string `json:"path"`
	Kind        string `json:"kind"` // text | property | tree | mixed | unknown
	CaseSibling string `json:"case_sibling,omitempty"`
}
