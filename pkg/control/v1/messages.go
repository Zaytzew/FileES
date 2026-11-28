// Package v1 defines the transport-neutral FileES control-plane protocol.
package v1

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"filees/pkg/guiblob"
	"filees/pkg/realmalias"
	"filees/pkg/realmbranding"
	publicmanifest "filees/public-shares/manifest"
	publicslug "filees/public-shares/slug"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
)

const Schema = "filees.control/v1"

type TicketType string

const (
	TicketCreateRepository TicketType = "CREATE_REPOSITORY"
	TicketInitialCommit    TicketType = "INITIAL_COMMIT"
	TicketStoragePreflight TicketType = "STORAGE_PREFLIGHT"
	TicketDeleteRepository TicketType = "DELETE_REPOSITORY"
	// TicketPrepareRepositoryRecovery publishes a capability for an already
	// completed DELETE_REPOSITORY operation. Keeping it separate lets older
	// deletion receipts (and retries after a client crash) acquire recovery
	// access without replaying the destructive request.
	TicketPrepareRepositoryRecovery TicketType = "PREPARE_REPOSITORY_RECOVERY"
	TicketClaimRealmAlias           TicketType = "CLAIM_REALM_ALIAS"
	TicketResolveOwnerLabels        TicketType = "RESOLVE_OWNER_LABELS"
	// TicketClientDeactivate lets an authenticated installation permanently remove
	// itself from a server. The server derives the target client from the SSH
	// session; the ticket carries no target ID beyond the required session
	// binding in Ticket.ClientID.
	TicketClientDeactivate TicketType = "CLIENT_DEACTIVATE"
	// TicketDetachClient is kept as a source-compatible alias for callers
	// compiled against the pre-rename API. Its wire value is CLIENT_DEACTIVATE.
	TicketDetachClient = TicketClientDeactivate
	// TicketMobilePairing is requested by an already-active desktop client
	// to mint a mobile pairing token for its own realm (never a payload-
	// supplied one - the worker resolves realm_id from the authenticated
	// session, same discipline as every other ticket type here).
	TicketMobilePairing TicketType = "MOBILE_PAIRING"
	// TicketRealmRemoveRequest starts the OTP-protected removal of the
	// authenticated realm's FileES participation. The payload intentionally
	// contains neither a realm ID nor any repository/client target.
	TicketRealmRemoveRequest TicketType = "REALM_REMOVE_REQUEST"
	// TicketRealmRemoveConfirm consumes the OTP for the same operation_id.
	// The server owns every destructive target from the request-time snapshot.
	TicketRealmRemoveConfirm TicketType = "REALM_REMOVE_CONFIRM"
	// TicketLoadRepositoryDump replaces a fresh, single-carrier-commit
	// repository's FSFS with the content of a user-supplied SVN dump. The
	// payload never carries a path or revision: the worker always resolves
	// the carrier as the sole file present on the target's own HEAD
	// (LOAD_REPOSITORY_DUMP_CONCEPT.md §3, §4).
	TicketLoadRepositoryDump     TicketType = "LOAD_REPOSITORY_DUMP"
	TicketGrantAccess            TicketType = "GRANT_ACCESS"
	TicketRevokeAccess           TicketType = "REVOKE_ACCESS"
	TicketListGrantRecipients    TicketType = "LIST_GRANT_RECIPIENTS"
	TicketSetRealmVisibility     TicketType = "SET_REALM_DIRECTORY_VISIBILITY"
	TicketGetGUIBlob             TicketType = "GET_GUI_BLOB"
	TicketSetGUIBlob             TicketType = "SET_GUI_BLOB"
	TicketGetRealmPublicBranding TicketType = "GET_REALM_PUBLIC_BRANDING"
	TicketSetRealmPublicBranding TicketType = "SET_REALM_PUBLIC_BRANDING"
	TicketListPublicShares       TicketType = "LIST_PUBLIC_SHARES"
	TicketCreatePublicShare      TicketType = "CREATE_PUBLIC_SHARE"
	TicketUpdatePublicShare      TicketType = "UPDATE_PUBLIC_SHARE"
	TicketRevokePublicShare      TicketType = "REVOKE_PUBLIC_SHARE"
	TicketDeletePublicShare      TicketType = "DELETE_PUBLIC_SHARE"
	TicketListUploadChannels     TicketType = "LIST_UPLOAD_CHANNELS"
	TicketCreateUploadChannel    TicketType = "CREATE_UPLOAD_CHANNEL"
	TicketUpdateUploadChannel    TicketType = "UPDATE_UPLOAD_CHANNEL"
	TicketRevokeUploadChannel    TicketType = "REVOKE_UPLOAD_CHANNEL"
	TicketDeleteUploadChannel    TicketType = "DELETE_UPLOAD_CHANNEL"
	TicketListQuarantine         TicketType = "LIST_QUARANTINE"
	TicketHideQuarantine         TicketType = "HIDE_QUARANTINE"
	TicketFetchQuarantine        TicketType = "FETCH_QUARANTINE"
	TicketListShelf              TicketType = "LIST_SHELF"
	// Lock release requests are ephemeral domain records tied to one SVN lock
	// token. The authenticated session supplies the actor; payloads never name
	// a requester or holder.
	TicketRequestLockRelease TicketType = "REQUEST_LOCK_RELEASE"
	TicketDismissLockRelease TicketType = "DISMISS_LOCK_RELEASE"
	TicketAcceptLockRelease  TicketType = "ACCEPT_LOCK_RELEASE"
	// payload carries no realm: the worker derives the owner from the
	// authenticated session, and a realm grant - including rw - never
	// satisfies ownership of a repository-wide policy.
	TicketSetRepositoryEditingPolicy TicketType = "SET_REPOSITORY_EDITING_POLICY"
	TicketSetGalleryDeclaration      TicketType = "SET_GALLERY_DECLARATION"
)

type ResultStatus string

const (
	ResultOK    ResultStatus = "ok"
	ResultError ResultStatus = "error"
)

type Ticket struct {
	Schema      string          `json:"schema"`
	OperationID string          `json:"operation_id"`
	RequestID   string          `json:"request_id"`
	Type        TicketType      `json:"type"`
	ClientID    string          `json:"client_id"`
	CreatedAt   string          `json:"created_at"`
	Payload     json.RawMessage `json:"payload"`
}

type Result struct {
	Schema      string          `json:"schema"`
	OperationID string          `json:"operation_id"`
	RequestID   string          `json:"request_id"`
	Type        TicketType      `json:"type"`
	Status      ResultStatus    `json:"status"`
	CompletedAt string          `json:"completed_at"`
	Result      json.RawMessage `json:"result,omitempty"`
	Error       *ErrorBody      `json:"error,omitempty"`
}

type ErrorBody struct {
	Code    string            `json:"code"`
	Message string            `json:"message"`
	Details map[string]string `json:"details,omitempty"`
}
type CreateRepositoryPayload struct {
	Name string `json:"name"`
}
type CreateRepositoryResult struct {
	RepoID  string `json:"repo_id"`
	RepoURL string `json:"repo_url"`
}
type InitialCommitPayload struct {
	RepoID   string `json:"repo_id"`
	Revision int64  `json:"revision"`
	Paths    int    `json:"paths"`
}
type InitialCommitResult struct {
	Acknowledged bool `json:"acknowledged"`
}
type DeleteRepositoryPayload struct {
	RepoID string `json:"repo_id"`
}
type DeleteRepositoryResult struct {
	RepoID      string `json:"repo_id"`
	RetainUntil string `json:"retain_until"`
}
type PrepareRepositoryRecoveryPayload struct {
	RepoID            string `json:"repo_id"`
	RecoveryPublicKey string `json:"recovery_public_key"`
}
type PrepareRepositoryRecoveryResult struct {
	Manifest RealmRecoveryManifest `json:"manifest"`
}
type StoragePreflightPayload struct {
	ContentBytes int64 `json:"content_bytes"`
	Paths        int   `json:"paths"`
}
type StoragePreflightResult struct {
	AvailableBytes       int64  `json:"available_bytes"`
	RequiredBytes        int64  `json:"required_bytes"`
	ReservationExpiresAt string `json:"reservation_expires_at,omitempty"`
}

// MobilePairingPayload is deliberately empty: the requesting realm is
// derived from the authenticated session, never from the payload.
type MobilePairingPayload struct{}
type MobilePairingResult struct {
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
}

type ClaimRealmAliasPayload struct {
	Alias string `json:"alias"`
}

type ClaimRealmAliasResult struct {
	Alias string `json:"alias"`
}

type ResolveOwnerLabelsPayload struct {
	OwnerIDs []string `json:"owner_ids"`
}

type ResolveOwnerLabelsResult struct {
	Labels map[string]string `json:"labels"`
}

type GrantAccessPayload struct {
	RepoID           string `json:"repo_id"`
	RecipientRealmID string `json:"recipient_realm_id"`
	Access           string `json:"access"`
}
type RevokeAccessPayload struct {
	RepoID           string `json:"repo_id"`
	RecipientRealmID string `json:"recipient_realm_id"`
}
type RealmGrantResult struct {
	RepoID           string `json:"repo_id"`
	RecipientRealmID string `json:"recipient_realm_id"`
	Access           string `json:"access,omitempty"`
	State            string `json:"state"`
}
type ListGrantRecipientsPayload struct {
	RepoID string `json:"repo_id,omitempty"`
}
type GrantRecipient struct {
	RealmID string `json:"realm_id"`
	Alias   string `json:"alias"`
	Access  string `json:"access,omitempty"`
	State   string `json:"state,omitempty"`
}
type ListGrantRecipientsResult struct {
	Recipients []GrantRecipient `json:"recipients"`
}
type SetRealmDirectoryVisibilityPayload struct {
	Visibility string `json:"visibility"`
}
type SetRealmDirectoryVisibilityResult struct {
	Visibility string `json:"visibility"`
}
type RealmPublicBrandingPayload struct {
	Branding realmbranding.Branding `json:"branding"`
}
type RealmPublicBrandingResult struct {
	Branding realmbranding.Branding `json:"branding"`
}

type SetRepositoryEditingPolicyPayload struct {
	RepoID string `json:"repo_id"`
	Policy string `json:"policy"`
}
type SetRepositoryEditingPolicyResult struct {
	RepoID string `json:"repo_id"`
	Policy string `json:"policy"`
}

type RequestLockReleasePayload struct {
	RepoID         string `json:"repo_id"`
	Path           string `json:"path"`
	ObservedLockID string `json:"observed_lock_id"`
}

type DecideLockReleasePayload struct {
	RequestID string `json:"request_id"`
}

// LockReleaseResult intentionally omits both client identities. They are
// session-derived server state and are exposed, with human labels, only by the
// appropriate client-view projections.
type LockReleaseResult struct {
	RequestID      string `json:"request_id"`
	RepoID         string `json:"repo_id"`
	Path           string `json:"path"`
	ObservedLockID string `json:"observed_lock_id"`
	State          string `json:"state"`
	ExpiresAt      string `json:"expires_at"`
}

type PublicShareObject struct {
	PublicID    string `json:"public_id"`
	RepoPath    string `json:"repo_path"`
	DisplayName string `json:"display_name"`
	Size        *int64 `json:"size,omitempty"`
}

// PublicShareDeclaration carries no owner realm: the worker always derives it
// from the authenticated session. PasswordHash is a verifier prepared on the
// client; plaintext passwords must never enter the SVN-backed ticket stream.
type PublicShareDeclaration struct {
	IncludeState      bool                `json:"include_state,omitempty"`
	ManageInvitations bool                `json:"manage_invitations,omitempty"`
	InvitationMessage string              `json:"invitation_message,omitempty"`
	ResendInvitations bool                `json:"resend_invitations,omitempty"`
	RepoID            string              `json:"repo_id"`
	SourceRoot        string              `json:"source_root"`
	Slug              string              `json:"slug"`
	Recipients        []string            `json:"recipients,omitempty"`
	PasswordHash      string              `json:"password_hash,omitempty"`
	DoNotFollow       *int64              `json:"do-not-follow,omitempty"`
	Objects           []PublicShareObject `json:"object_map"`
}

type CreatePublicSharePayload struct{ PublicShareDeclaration }
type UpdatePublicSharePayload struct {
	ChannelID    string `json:"channel_id"`
	KeepPassword bool   `json:"keep_password,omitempty"`
	PublicShareDeclaration
}
type ListPublicSharesPayload struct {
	IncludeInvitations bool   `json:"include_invitations,omitempty"`
	RepoID             string `json:"repo_id"`
}
type PublicShareSummary struct {
	InvitationMessage string              `json:"invitation_message,omitempty"`
	PublicURL         string              `json:"public_url,omitempty"`
	ChannelID         string              `json:"channel_id"`
	RepoID            string              `json:"repo_id"`
	Alias             string              `json:"alias"`
	Slug              string              `json:"slug"`
	State             string              `json:"state"`
	SourceRoot        string              `json:"source_root"`
	Recipients        []string            `json:"recipients,omitempty"`
	PasswordProtected bool                `json:"password_protected,omitempty"`
	DoNotFollow       *int64              `json:"do-not-follow,omitempty"`
	Objects           []PublicShareObject `json:"object_map"`
	UpdatedAt         string              `json:"updated_at"`
}
type ListPublicSharesResult struct {
	CanManageInvitations bool                 `json:"can_manage_invitations,omitempty"`
	Shares               []PublicShareSummary `json:"shares"`
}
type RevokePublicSharePayload struct {
	ChannelID    string `json:"channel_id"`
	IncludeState bool   `json:"include_state,omitempty"`
}
type DeletePublicSharePayload struct {
	ChannelID    string `json:"channel_id"`
	IncludeState bool   `json:"include_state,omitempty"`
}

// PublicShareStateReceipt is canonical mutation output, requested explicitly
// by clients supporting the differential state lane. It carries no credentials.
type PublicShareStateReceipt struct {
	RealmID         string              `json:"realm_id"`
	RepoID          string              `json:"repo_id"`
	RepoDisplayName string              `json:"repo_display_name"`
	Share           *PublicShareSummary `json:"share,omitempty"` // nil only for deletion
}
type PublicShareResult struct {
	StateReceipt        *PublicShareStateReceipt `json:"state_receipt,omitempty"`
	ChannelID           string                   `json:"channel_id"`
	Alias               string                   `json:"alias"`
	Slug                string                   `json:"slug"`
	State               string                   `json:"state"`
	RecipientDeliveries int                      `json:"recipient_deliveries,omitempty"`
}

// UploadChannelDeclaration is the owner-supplied CREATE/UPDATE body. Owner
// realm and upload_repo_id are never client-chosen: the worker derives the
// former from the session and allocates the latter as a normal repository.
type UploadChannelDeclaration struct {
	ManageInvitations bool     `json:"manage_invitations,omitempty"`
	InvitationMessage string   `json:"invitation_message,omitempty"`
	ResendInvitations bool     `json:"resend_invitations,omitempty"`
	AuthorityRepoID   string   `json:"authority_repo_id"`
	Slug              string   `json:"slug"`
	Kind              string   `json:"kind,omitempty"`
	Recipients        []string `json:"recipients"`
	RequireOTP        bool     `json:"require_otp,omitempty"`
	CollisionPolicy   string   `json:"collision_policy,omitempty"`
}

type CreateUploadChannelPayload struct{ UploadChannelDeclaration }
type UpdateUploadChannelPayload struct {
	ChannelID string `json:"channel_id"`
	UploadChannelDeclaration
}
type ListUploadChannelsPayload struct {
	IncludeInvitations bool   `json:"include_invitations,omitempty"`
	AuthorityRepoID    string `json:"authority_repo_id"`
}
type RevokeUploadChannelPayload struct {
	ChannelID string `json:"channel_id"`
}
type DeleteUploadChannelPayload struct {
	ChannelID string `json:"channel_id"`
}

type UploadChannelSummary struct {
	InvitationMessage string   `json:"invitation_message,omitempty"`
	ChannelID         string   `json:"channel_id"`
	AuthorityRepoID   string   `json:"authority_repo_id"`
	UploadRepoID      string   `json:"upload_repo_id"`
	Alias             string   `json:"alias"`
	Slug              string   `json:"slug"`
	Kind              string   `json:"kind,omitempty"`
	State             string   `json:"state"`
	Recipients        []string `json:"recipients"`
	RequireOTP        bool     `json:"require_otp,omitempty"`
	CollisionPolicy   string   `json:"collision_policy"`
	UpdatedAt         string   `json:"updated_at"`
}

type ListUploadChannelsResult struct {
	CanManageInvitations bool                   `json:"can_manage_invitations,omitempty"`
	Channels             []UploadChannelSummary `json:"channels"`
	QuarantineAlias      string                 `json:"quarantine_alias,omitempty"`
	QuarantineSlug       string                 `json:"quarantine_slug,omitempty"`
	QuarantineInvitation string                 `json:"quarantine_invitation,omitempty"`
}

type UploadChannelResult struct {
	ChannelID            string `json:"channel_id"`
	Alias                string `json:"alias"`
	Slug                 string `json:"slug"`
	State                string `json:"state"`
	UploadRepoID         string `json:"upload_repo_id"`
	UploadRepoURL        string `json:"upload_repo_url,omitempty"`
	TrashRepoID          string `json:"trash_repo_id,omitempty"`
	TrashRepoURL         string `json:"trash_repo_url,omitempty"`
	RecipientDeliveries  int    `json:"recipient_deliveries,omitempty"`
	QuarantineAlias      string `json:"quarantine_alias,omitempty"`
	QuarantineSlug       string `json:"quarantine_slug,omitempty"`
	QuarantineInvitation string `json:"quarantine_invitation,omitempty"`
}

type ListQuarantinePayload struct{}
type HideQuarantinePayload struct {
	UploadID string `json:"upload_id"`
}
type FetchQuarantinePayload struct {
	UploadID string `json:"upload_id"`
}
type QuarantineItem struct {
	UploadID       string `json:"upload_id"`
	OriginalName   string `json:"original_name"`
	Size           int64  `json:"size"`
	AVVerdict      string `json:"av_verdict,omitempty"`
	ReceivedAt     string `json:"received_at"`
	RemainingHours int    `json:"remaining_hours"`
}

// ListShelfPayload asks what is waiting on one shelf. The channel is named
// rather than inferred: an owner may hold several, and a listing that silently
// picked one would answer a different question than the one asked.
type ListShelfPayload struct {
	ChannelID string `json:"channel_id"`
}

// ShelfItem is one accepted file, as the owner's browser sees it.
//
// It carries no contributor identity. Who exercised which invitation lives in
// the encrypted event record and is resolvable only with the private key kept
// apart from the accepting machine (UPLOAD_CHANNEL_CONCEPT.md 10a); a listing
// is not the place to hand that out.
type ShelfItem struct {
	UploadID     string `json:"upload_id"`
	RepoPath     string `json:"repo_path"`
	OriginalName string `json:"original_name"`
	Size         int64  `json:"size,omitempty"`
	SHA256       string `json:"sha256,omitempty"`
	Revision     int64  `json:"revision,omitempty"`
	AcceptedAt   string `json:"accepted_at"`
}

type ListShelfResult struct {
	ChannelID string      `json:"channel_id"`
	Items     []ShelfItem `json:"items"`
}

type QuarantinePurged struct {
	UploadID     string `json:"upload_id"`
	OriginalName string `json:"original_name"`
	PurgedAt     string `json:"purged_at"`
}
type ListQuarantineResult struct {
	Items   []QuarantineItem   `json:"items"`
	Purged  []QuarantinePurged `json:"purged,omitempty"`
	Message string             `json:"message,omitempty"`
}
type HideQuarantineResult struct {
	UploadID string `json:"upload_id"`
}
type FetchQuarantineResult struct {
	UploadID       string `json:"upload_id"`
	OriginalName   string `json:"original_name"`
	Payload        []byte `json:"payload"`
	RemainingHours int    `json:"remaining_hours"`
}

type ClientDeactivatePayload struct{}
type ClientDeactivateResult struct {
	ServiceRevision int64 `json:"service_revision"`
}
type DetachClientPayload = ClientDeactivatePayload
type DetachClientResult = ClientDeactivateResult

type RealmRemoveRequestPayload struct {
	NotificationEmail string `json:"notification_email"`
	ErasureRequested  bool   `json:"erasure_requested"`
	RecoveryPublicKey string `json:"recovery_public_key"`
}
type RealmRemoveRequestResult struct {
	ExpiresAt            string `json:"expires_at"`
	ActiveClientCount    int    `json:"active_client_count"`
	OwnedRepositoryCount int    `json:"owned_repository_count"`
	ForeignGrantCount    int    `json:"foreign_grant_count"`
	AdminContact         string `json:"admin_contact"`
}
type RealmRemoveConfirmPayload struct {
	OTP string `json:"otp"`
}
type RealmRemoveConfirmResult struct {
	State            string                `json:"state"`
	Manifest         RealmRecoveryManifest `json:"manifest"`
	AdminContact     string                `json:"admin_contact"`
	ErasureRequested bool                  `json:"erasure_requested"`
	ErasureMaxDays   int                   `json:"erasure_max_days,omitempty"`
}

// LoadRepositoryDumpPayload carries no path and no revision: the worker
// always resolves the carrier itself, from the target's own HEAD, never from
// a client-supplied specific (LOAD_REPOSITORY_DUMP_CONCEPT.md §3).
type LoadRepositoryDumpPayload struct {
	RepoID                   string `json:"repo_id"`
	ApplyCurrentIgnorePolicy bool   `json:"apply_current_ignore_policy,omitempty"`
	KeepLastRevisions        *int   `json:"keep_last_revisions,omitempty"`
}
type LoadRepositoryDumpResult struct {
	RepoID  string `json:"repo_id"`
	OldUUID string `json:"old_uuid"`
	NewUUID string `json:"new_uuid"`
	// SourceRevisionRange is the range actually materialized after filtering
	// and any keep_last_revisions bound - what happened, not what was asked.
	SourceRevisionRange string            `json:"source_revision_range"`
	IgnorePolicyVersion string            `json:"ignore_policy_version,omitempty"`
	ToolVersions        map[string]string `json:"tool_versions"`
}
type RealmRecoveryArchive struct {
	ArchiveID string `json:"archive_id"`
	RepoID    string `json:"repo_id"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
}
type RealmRecoveryManifest struct {
	Schema          string                 `json:"schema"`
	OperationID     string                 `json:"operation_id"`
	RealmID         string                 `json:"realm_id"`
	Archives        []RealmRecoveryArchive `json:"archives"`
	DownloadUntil   time.Time              `json:"download_until"`
	AdminGraceUntil time.Time              `json:"admin_grace_until"`
	CreatedAt       time.Time              `json:"created_at"`
}

func NewTicket(operationID, requestID string, typ TicketType, clientID string, payload any, now time.Time) (Ticket, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return Ticket{}, fmt.Errorf("marshal control ticket payload: %w", err)
	}
	t := Ticket{Schema: Schema, OperationID: operationID, RequestID: requestID, Type: typ, ClientID: strings.TrimSpace(clientID), CreatedAt: now.UTC().Format(time.RFC3339Nano), Payload: raw}
	return t, t.Validate()
}

func NewSuccessResult(operationID, requestID string, typ TicketType, payload any, now time.Time) (Result, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return Result{}, fmt.Errorf("marshal control result payload: %w", err)
	}
	r := Result{Schema: Schema, OperationID: operationID, RequestID: requestID, Type: typ, Status: ResultOK, CompletedAt: now.UTC().Format(time.RFC3339Nano), Result: raw}
	return r, r.Validate()
}

func NewErrorResult(operationID, requestID string, typ TicketType, body ErrorBody, now time.Time) (Result, error) {
	r := Result{Schema: Schema, OperationID: operationID, RequestID: requestID, Type: typ, Status: ResultError, CompletedAt: now.UTC().Format(time.RFC3339Nano), Error: &body}
	return r, r.Validate()
}

func ParseTicket(raw []byte) (Ticket, error) {
	var ticket Ticket
	if err := decodeStrict(raw, &ticket); err != nil {
		return Ticket{}, err
	}
	return ticket, ticket.Validate()
}

func ParseResult(raw []byte) (Result, error) {
	var result Result
	if err := decodeStrict(raw, &result); err != nil {
		return Result{}, err
	}
	return result, result.Validate()
}

func (t Ticket) Validate() error {
	if t.Schema != Schema {
		return fmt.Errorf("unsupported control schema %q", t.Schema)
	}
	if err := validateUUID("operation_id", t.OperationID); err != nil {
		return err
	}
	if err := validateUUID("request_id", t.RequestID); err != nil {
		return err
	}
	if strings.TrimSpace(t.ClientID) == "" {
		return errors.New("client_id is required")
	}
	if _, err := time.Parse(time.RFC3339Nano, t.CreatedAt); err != nil {
		return fmt.Errorf("invalid created_at: %w", err)
	}
	switch t.Type {
	case TicketSetGalleryDeclaration:
		_, err := ParseGalleryDeclaration(t.Payload)
		return err
	case TicketStoragePreflight:
		var p StoragePreflightPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("STORAGE_PREFLIGHT payload: %w", err)
		}
		if p.ContentBytes < 0 || p.Paths < 0 {
			return errors.New("STORAGE_PREFLIGHT sizes cannot be negative")
		}
	case TicketCreateRepository:
		var p CreateRepositoryPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("CREATE_REPOSITORY payload: %w", err)
		}
		if strings.TrimSpace(p.Name) == "" {
			return errors.New("CREATE_REPOSITORY payload.name is required")
		}
	case TicketInitialCommit:
		var p InitialCommitPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("INITIAL_COMMIT payload: %w", err)
		}
		// INITIAL_COMMIT is the one ticket type where a previously-issued
		// repo_id travels back from the client, so it is the one place a
		// client-chosen string reaches server-side path construction. It must
		// be held to the same UUID shape as operation_id/request_id above; a
		// bare non-empty check would let "../.." through to filepath.Join.
		if err := validateUUID("INITIAL_COMMIT payload.repo_id", p.RepoID); err != nil {
			return err
		}
		if p.Revision < 0 {
			return errors.New("INITIAL_COMMIT payload.revision cannot be negative")
		}
		if p.Paths < 0 {
			return errors.New("INITIAL_COMMIT payload.paths cannot be negative")
		}
		if p.Revision == 0 && p.Paths != 0 {
			return errors.New("INITIAL_COMMIT revision zero requires an empty snapshot")
		}
	case TicketDeleteRepository:
		var p DeleteRepositoryPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("DELETE_REPOSITORY payload: %w", err)
		}
		if err := validateUUID("DELETE_REPOSITORY payload.repo_id", p.RepoID); err != nil {
			return err
		}
	case TicketPrepareRepositoryRecovery:
		var p PrepareRepositoryRecoveryPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("PREPARE_REPOSITORY_RECOVERY payload: %w", err)
		}
		if err := validateUUID("PREPARE_REPOSITORY_RECOVERY payload.repo_id", p.RepoID); err != nil {
			return err
		}
		if err := validateRecoveryPublicKey(p.RecoveryPublicKey); err != nil {
			return fmt.Errorf("PREPARE_REPOSITORY_RECOVERY recovery_public_key: %w", err)
		}
	case TicketMobilePairing:
		var p MobilePairingPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("MOBILE_PAIRING payload: %w", err)
		}
	case TicketClaimRealmAlias:
		var p ClaimRealmAliasPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("CLAIM_REALM_ALIAS payload: %w", err)
		}
		if _, err := realmalias.Normalize(p.Alias); err != nil {
			return fmt.Errorf("CLAIM_REALM_ALIAS alias: %w", err)
		}
	case TicketResolveOwnerLabels:
		var p ResolveOwnerLabelsPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("RESOLVE_OWNER_LABELS payload: %w", err)
		}
		if len(p.OwnerIDs) == 0 || len(p.OwnerIDs) > 128 {
			return errors.New("RESOLVE_OWNER_LABELS requires 1 to 128 owner IDs")
		}
		seen := make(map[string]struct{}, len(p.OwnerIDs))
		for _, id := range p.OwnerIDs {
			if err := validateUUID("RESOLVE_OWNER_LABELS owner_id", id); err != nil {
				return err
			}
			if _, duplicate := seen[id]; duplicate {
				return errors.New("RESOLVE_OWNER_LABELS contains duplicate owner ID")
			}
			seen[id] = struct{}{}
		}
	case TicketGrantAccess:
		var p GrantAccessPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("GRANT_ACCESS payload: %w", err)
		}
		if err := validateUUID("GRANT_ACCESS payload.repo_id", p.RepoID); err != nil {
			return err
		}
		if err := validateUUID("GRANT_ACCESS payload.recipient_realm_id", p.RecipientRealmID); err != nil {
			return err
		}
		if p.Access != "r" && p.Access != "rw" {
			return errors.New("GRANT_ACCESS payload.access must be r or rw")
		}
	case TicketRevokeAccess:
		var p RevokeAccessPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("REVOKE_ACCESS payload: %w", err)
		}
		if err := validateUUID("REVOKE_ACCESS payload.repo_id", p.RepoID); err != nil {
			return err
		}
		if err := validateUUID("REVOKE_ACCESS payload.recipient_realm_id", p.RecipientRealmID); err != nil {
			return err
		}
	case TicketListGrantRecipients:
		var p ListGrantRecipientsPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("LIST_GRANT_RECIPIENTS payload: %w", err)
		}
		if p.RepoID != "" {
			if err := validateUUID("LIST_GRANT_RECIPIENTS payload.repo_id", p.RepoID); err != nil {
				return err
			}
		}
	case TicketSetRealmVisibility:
		var p SetRealmDirectoryVisibilityPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("SET_REALM_DIRECTORY_VISIBILITY payload: %w", err)
		}
		if p.Visibility != "hidden" && p.Visibility != "listed" {
			return errors.New("SET_REALM_DIRECTORY_VISIBILITY visibility must be hidden or listed")
		}
	case TicketGetGUIBlob:
		var p struct{}
		if err := decodeStrict(t.Payload, &p); err != nil {
			return err
		}
	case TicketSetGUIBlob:
		var p guiblob.Write
		if err := decodeStrict(t.Payload, &p); err != nil {
			return err
		}
		if err := p.Validate(); err != nil {
			return err
		}
	case TicketGetRealmPublicBranding:
		var p struct{}
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("GET_REALM_PUBLIC_BRANDING payload: %w", err)
		}
	case TicketSetRealmPublicBranding:
		var p RealmPublicBrandingPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("SET_REALM_PUBLIC_BRANDING payload: %w", err)
		}
		if normalized, err := realmbranding.Normalize(p.Branding); err != nil || normalized != p.Branding {
			return errors.New("SET_REALM_PUBLIC_BRANDING payload is invalid or non-canonical")
		}
	case TicketSetRepositoryEditingPolicy:
		var p SetRepositoryEditingPolicyPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("SET_REPOSITORY_EDITING_POLICY payload: %w", err)
		}
		if _, err := uuid.Parse(p.RepoID); err != nil {
			return errors.New("SET_REPOSITORY_EDITING_POLICY repo_id must be a UUID")
		}
		// Both spellings of the default are accepted on the wire; the worker
		// normalises before storing so the empty form is what gets projected.
		if p.Policy != "" && p.Policy != "free" && p.Policy != "lock_required" {
			return errors.New("SET_REPOSITORY_EDITING_POLICY policy must be free or lock_required")
		}
	case TicketArmPassportAcquisition, TicketSettlePassportAcquisition, TicketExpirePassportPath:
		var p PassportExecutionPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return err
		}
		return p.Validate(t.Type == TicketExpirePassportPath)
	case TicketCancelPassportPreparation:
		var p CancelPassportPreparationPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return err
		}
		if p.Preparation.ClientID != t.ClientID || p.Preparation.OperationID == t.OperationID {
			return errors.New("cancellation actor or operation mismatch")
		}
		return p.Validate()
	case TicketPreparePassportReplacement:
		var p PreparePassportReplacementPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return err
		}
		return p.Validate()
	case TicketRequestLockRelease:
		var p RequestLockReleasePayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("REQUEST_LOCK_RELEASE payload: %w", err)
		}
		if err := validateUUID("REQUEST_LOCK_RELEASE payload.repo_id", p.RepoID); err != nil {
			return err
		}
		if err := validateLockReleasePath(p.Path); err != nil {
			return err
		}
		if err := validateObservedLockID(p.ObservedLockID); err != nil {
			return err
		}
	case TicketDismissLockRelease, TicketAcceptLockRelease:
		var p DecideLockReleasePayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("lock release decision payload: %w", err)
		}
		if err := validateUUID("lock release decision payload.request_id", p.RequestID); err != nil {
			return err
		}
	case TicketListPublicShares:
		var p ListPublicSharesPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("LIST_PUBLIC_SHARES payload: %w", err)
		}
		if err := validateUUID("LIST_PUBLIC_SHARES payload.repo_id", p.RepoID); err != nil {
			return err
		}
	case TicketCreatePublicShare:
		var p CreatePublicSharePayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("CREATE_PUBLIC_SHARE payload: %w", err)
		}
		if p.ResendInvitations {
			return errors.New("create cannot resend invitations")
		}
		if err := validatePublicShareDeclaration(p.PublicShareDeclaration); err != nil {
			return fmt.Errorf("CREATE_PUBLIC_SHARE payload: %w", err)
		}
	case TicketUpdatePublicShare:
		var p UpdatePublicSharePayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("UPDATE_PUBLIC_SHARE payload: %w", err)
		}
		if err := validateUUID("UPDATE_PUBLIC_SHARE payload.channel_id", p.ChannelID); err != nil {
			return err
		}
		if err := validatePublicShareDeclaration(p.PublicShareDeclaration); err != nil {
			return fmt.Errorf("UPDATE_PUBLIC_SHARE payload: %w", err)
		}
		if p.KeepPassword && (p.PasswordHash != "" || len(p.Recipients) > 0) {
			return errors.New("UPDATE_PUBLIC_SHARE keep_password requires an open declaration without a new verifier")
		}
	case TicketRevokePublicShare:
		var p RevokePublicSharePayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("REVOKE_PUBLIC_SHARE payload: %w", err)
		}
		if err := validateUUID("REVOKE_PUBLIC_SHARE payload.channel_id", p.ChannelID); err != nil {
			return err
		}
	case TicketDeletePublicShare:
		var p DeletePublicSharePayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("DELETE_PUBLIC_SHARE payload: %w", err)
		}
		if err := validateUUID("DELETE_PUBLIC_SHARE payload.channel_id", p.ChannelID); err != nil {
			return err
		}
	case TicketListUploadChannels:
		var p ListUploadChannelsPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("LIST_UPLOAD_CHANNELS payload: %w", err)
		}
		if err := validateUUID("LIST_UPLOAD_CHANNELS payload.authority_repo_id", p.AuthorityRepoID); err != nil {
			return err
		}
	case TicketCreateUploadChannel:
		var p CreateUploadChannelPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("CREATE_UPLOAD_CHANNEL payload: %w", err)
		}
		if err := validateUploadChannelDeclaration(p.UploadChannelDeclaration); err != nil {
			return fmt.Errorf("CREATE_UPLOAD_CHANNEL payload: %w", err)
		}
		if p.ResendInvitations {
			return errors.New("resend requires an existing shelf")
		}
	case TicketUpdateUploadChannel:
		var p UpdateUploadChannelPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("UPDATE_UPLOAD_CHANNEL payload: %w", err)
		}
		if err := validateUUID("UPDATE_UPLOAD_CHANNEL payload.channel_id", p.ChannelID); err != nil {
			return err
		}
		if err := validateUploadChannelDeclaration(p.UploadChannelDeclaration); err != nil {
			return fmt.Errorf("UPDATE_UPLOAD_CHANNEL payload: %w", err)
		}
	case TicketRevokeUploadChannel:
		var p RevokeUploadChannelPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("REVOKE_UPLOAD_CHANNEL payload: %w", err)
		}
		if err := validateUUID("REVOKE_UPLOAD_CHANNEL payload.channel_id", p.ChannelID); err != nil {
			return err
		}
	case TicketDeleteUploadChannel:
		var p DeleteUploadChannelPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("DELETE_UPLOAD_CHANNEL payload: %w", err)
		}
		if err := validateUUID("DELETE_UPLOAD_CHANNEL payload.channel_id", p.ChannelID); err != nil {
			return err
		}
	case TicketListQuarantine:
		var p ListQuarantinePayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("LIST_QUARANTINE payload: %w", err)
		}
	case TicketHideQuarantine:
		var p HideQuarantinePayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("HIDE_QUARANTINE payload: %w", err)
		}
		if err := validateUUID("HIDE_QUARANTINE payload.upload_id", p.UploadID); err != nil {
			return err
		}
	case TicketFetchQuarantine:
		var p FetchQuarantinePayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("FETCH_QUARANTINE payload: %w", err)
		}
		if err := validateUUID("FETCH_QUARANTINE payload.upload_id", p.UploadID); err != nil {
			return err
		}
	case TicketListShelf:
		var p ListShelfPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("LIST_SHELF payload: %w", err)
		}
		if err := validateUUID("LIST_SHELF payload.channel_id", p.ChannelID); err != nil {
			return err
		}
	case TicketClientDeactivate:
		var p ClientDeactivatePayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("CLIENT_DEACTIVATE payload: %w", err)
		}
	case TicketRealmRemoveRequest:
		var p RealmRemoveRequestPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("REALM_REMOVE_REQUEST payload: %w", err)
		}
		if _, err := validatePlainEmail(p.NotificationEmail); err != nil {
			return fmt.Errorf("REALM_REMOVE_REQUEST notification_email: %w", err)
		}
		if err := validateRecoveryPublicKey(p.RecoveryPublicKey); err != nil {
			return fmt.Errorf("REALM_REMOVE_REQUEST recovery_public_key: %w", err)
		}
	case TicketRealmRemoveConfirm:
		var p RealmRemoveConfirmPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("REALM_REMOVE_CONFIRM payload: %w", err)
		}
		if !validRealmRemovalOTP(p.OTP) {
			return errors.New("REALM_REMOVE_CONFIRM otp is invalid")
		}
	case TicketLoadRepositoryDump:
		var p LoadRepositoryDumpPayload
		if err := decodeStrict(t.Payload, &p); err != nil {
			return fmt.Errorf("LOAD_REPOSITORY_DUMP payload: %w", err)
		}
		if err := validateUUID("LOAD_REPOSITORY_DUMP payload.repo_id", p.RepoID); err != nil {
			return err
		}
		if p.KeepLastRevisions != nil && *p.KeepLastRevisions < 1 {
			return errors.New("LOAD_REPOSITORY_DUMP payload.keep_last_revisions must be at least 1")
		}
	default:
		return fmt.Errorf("unsupported ticket type %q", t.Type)
	}
	return nil
}

func (r Result) Validate() error {
	if r.Schema != Schema {
		return fmt.Errorf("unsupported control schema %q", r.Schema)
	}
	if err := validateUUID("operation_id", r.OperationID); err != nil {
		return err
	}
	if err := validateUUID("request_id", r.RequestID); err != nil {
		return err
	}
	if _, err := time.Parse(time.RFC3339Nano, r.CompletedAt); err != nil {
		return fmt.Errorf("invalid completed_at: %w", err)
	}
	if r.Type != TicketSetGalleryDeclaration && r.Type != TicketGetGUIBlob && r.Type != TicketSetGUIBlob && r.Type != TicketArmPassportAcquisition && r.Type != TicketSettlePassportAcquisition && r.Type != TicketExpirePassportPath && r.Type != TicketCancelPassportPreparation && r.Type != TicketPreparePassportReplacement && r.Type != TicketStoragePreflight && r.Type != TicketCreateRepository && r.Type != TicketInitialCommit && r.Type != TicketDeleteRepository && r.Type != TicketPrepareRepositoryRecovery && r.Type != TicketMobilePairing && r.Type != TicketClaimRealmAlias && r.Type != TicketResolveOwnerLabels && r.Type != TicketClientDeactivate && r.Type != TicketRealmRemoveRequest && r.Type != TicketRealmRemoveConfirm && r.Type != TicketLoadRepositoryDump && r.Type != TicketGrantAccess && r.Type != TicketRevokeAccess && r.Type != TicketListGrantRecipients && r.Type != TicketSetRealmVisibility && r.Type != TicketGetRealmPublicBranding && r.Type != TicketSetRealmPublicBranding && r.Type != TicketListPublicShares && r.Type != TicketCreatePublicShare && r.Type != TicketUpdatePublicShare && r.Type != TicketRevokePublicShare && r.Type != TicketDeletePublicShare && r.Type != TicketListUploadChannels && r.Type != TicketCreateUploadChannel && r.Type != TicketUpdateUploadChannel && r.Type != TicketRevokeUploadChannel && r.Type != TicketDeleteUploadChannel && r.Type != TicketListQuarantine && r.Type != TicketHideQuarantine && r.Type != TicketFetchQuarantine && r.Type != TicketListShelf && r.Type != TicketSetRepositoryEditingPolicy && r.Type != TicketRequestLockRelease && r.Type != TicketDismissLockRelease && r.Type != TicketAcceptLockRelease {
		return fmt.Errorf("unsupported ticket type %q", r.Type)
	}
	switch r.Status {
	case ResultOK:
		if r.Error != nil {
			return errors.New("successful result cannot contain error")
		}
		return validateSuccessPayload(r)
	case ResultError:
		if r.Error == nil || strings.TrimSpace(r.Error.Code) == "" || strings.TrimSpace(r.Error.Message) == "" {
			return errors.New("error result requires error code and message")
		}
		if len(r.Result) != 0 && string(r.Result) != "null" {
			return errors.New("error result cannot contain success payload")
		}
		return nil
	default:
		return fmt.Errorf("unsupported result status %q", r.Status)
	}
}

func validateSuccessPayload(r Result) error {
	switch r.Type {
	case TicketSetGalleryDeclaration:
		_, err := ParseGalleryDeclaration(r.Result)
		return err
	case TicketStoragePreflight:
		var result StoragePreflightResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("STORAGE_PREFLIGHT result: %w", err)
		}
		if result.AvailableBytes < 0 || result.RequiredBytes < 0 {
			return errors.New("STORAGE_PREFLIGHT result sizes cannot be negative")
		}
		if result.ReservationExpiresAt != "" {
			if _, err := time.Parse(time.RFC3339Nano, result.ReservationExpiresAt); err != nil {
				return fmt.Errorf("invalid STORAGE_PREFLIGHT reservation expiry: %w", err)
			}
		}
	case TicketCreateRepository:
		var result CreateRepositoryResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("CREATE_REPOSITORY result: %w", err)
		}
		if strings.TrimSpace(result.RepoID) == "" || strings.TrimSpace(result.RepoURL) == "" {
			return errors.New("CREATE_REPOSITORY result requires repo_id and repo_url")
		}
	case TicketInitialCommit:
		var result InitialCommitResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("INITIAL_COMMIT result: %w", err)
		}
		if !result.Acknowledged {
			return errors.New("INITIAL_COMMIT result must be acknowledged")
		}
	case TicketDeleteRepository:
		var result DeleteRepositoryResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("DELETE_REPOSITORY result: %w", err)
		}
		if err := validateUUID("DELETE_REPOSITORY result.repo_id", result.RepoID); err != nil {
			return err
		}
		if _, err := time.Parse(time.RFC3339Nano, result.RetainUntil); err != nil {
			return fmt.Errorf("invalid DELETE_REPOSITORY retain_until: %w", err)
		}
	case TicketPrepareRepositoryRecovery:
		var result PrepareRepositoryRecoveryResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("PREPARE_REPOSITORY_RECOVERY result: %w", err)
		}
		if err := validateRealmRecoveryManifest(result.Manifest); err != nil {
			return err
		}
	case TicketMobilePairing:
		var result MobilePairingResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("MOBILE_PAIRING result: %w", err)
		}
		if strings.TrimSpace(result.Token) == "" {
			return errors.New("MOBILE_PAIRING result requires token")
		}
		if _, err := time.Parse(time.RFC3339Nano, result.ExpiresAt); err != nil {
			return fmt.Errorf("invalid MOBILE_PAIRING expires_at: %w", err)
		}
	case TicketClaimRealmAlias:
		var result ClaimRealmAliasResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("CLAIM_REALM_ALIAS result: %w", err)
		}
		if _, err := realmalias.Normalize(result.Alias); err != nil {
			return fmt.Errorf("CLAIM_REALM_ALIAS result alias: %w", err)
		}
	case TicketResolveOwnerLabels:
		var result ResolveOwnerLabelsResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("RESOLVE_OWNER_LABELS result: %w", err)
		}
		if len(result.Labels) > 128 {
			return errors.New("RESOLVE_OWNER_LABELS result contains too many labels")
		}
		for id, label := range result.Labels {
			if err := validateUUID("RESOLVE_OWNER_LABELS result owner_id", id); err != nil {
				return err
			}
			if _, err := realmalias.Normalize(label); err != nil {
				return fmt.Errorf("RESOLVE_OWNER_LABELS result label: %w", err)
			}
		}
	case TicketGrantAccess, TicketRevokeAccess:
		var result RealmGrantResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("realm grant result: %w", err)
		}
		if err := validateUUID("realm grant result.repo_id", result.RepoID); err != nil {
			return err
		}
		if err := validateUUID("realm grant result.recipient_realm_id", result.RecipientRealmID); err != nil {
			return err
		}
		if r.Type == TicketGrantAccess && (result.State != "active" || (result.Access != "r" && result.Access != "rw")) {
			return errors.New("GRANT_ACCESS result is invalid")
		}
		if r.Type == TicketRevokeAccess && (result.State != "revoked" || result.Access != "") {
			return errors.New("REVOKE_ACCESS result is invalid")
		}
	case TicketListGrantRecipients:
		var result ListGrantRecipientsResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("LIST_GRANT_RECIPIENTS result: %w", err)
		}
		if len(result.Recipients) > 1024 {
			return errors.New("LIST_GRANT_RECIPIENTS result is too large")
		}
		seen := map[string]bool{}
		for _, recipient := range result.Recipients {
			if err := validateUUID("LIST_GRANT_RECIPIENTS result.realm_id", recipient.RealmID); err != nil {
				return err
			}
			if seen[recipient.RealmID] {
				return errors.New("LIST_GRANT_RECIPIENTS result contains duplicate realm")
			}
			seen[recipient.RealmID] = true
			if _, err := realmalias.Normalize(recipient.Alias); err != nil {
				return fmt.Errorf("LIST_GRANT_RECIPIENTS alias: %w", err)
			}
			if recipient.State == "" {
				if recipient.Access != "" {
					return errors.New("LIST_GRANT_RECIPIENTS ungranted recipient has access")
				}
				continue
			}
			if recipient.State != "active" && recipient.State != "revoked" {
				return errors.New("LIST_GRANT_RECIPIENTS result has invalid grant state")
			}
			if recipient.State == "active" && recipient.Access != "r" && recipient.Access != "rw" {
				return errors.New("LIST_GRANT_RECIPIENTS active grant has invalid access")
			}
			if recipient.State == "revoked" && recipient.Access != "" {
				return errors.New("LIST_GRANT_RECIPIENTS revoked grant has access")
			}
		}
	case TicketSetRealmVisibility:
		var result SetRealmDirectoryVisibilityResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("SET_REALM_DIRECTORY_VISIBILITY result: %w", err)
		}
		if result.Visibility != "hidden" && result.Visibility != "listed" {
			return errors.New("SET_REALM_DIRECTORY_VISIBILITY result is invalid")
		}
	case TicketGetGUIBlob, TicketSetGUIBlob:
		var state guiblob.State
		if err := decodeStrict(r.Result, &state); err != nil {
			return err
		}
		if err := state.Validate(); err != nil {
			return err
		}
	case TicketGetRealmPublicBranding, TicketSetRealmPublicBranding:
		var result RealmPublicBrandingResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("REALM_PUBLIC_BRANDING result: %w", err)
		}
		if normalized, err := realmbranding.Normalize(result.Branding); err != nil || normalized != result.Branding {
			return errors.New("REALM_PUBLIC_BRANDING result is invalid or non-canonical")
		}
	case TicketSetRepositoryEditingPolicy:
		var result SetRepositoryEditingPolicyResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("SET_REPOSITORY_EDITING_POLICY result: %w", err)
		}
		if _, err := uuid.Parse(result.RepoID); err != nil {
			return errors.New("SET_REPOSITORY_EDITING_POLICY result repo_id must be a UUID")
		}
		// The result reports the stored value, which is already normalised:
		// the default is the empty string and never the "free" alias.
		if result.Policy != "" && result.Policy != "lock_required" {
			return errors.New("SET_REPOSITORY_EDITING_POLICY result policy is invalid")
		}
	case TicketArmPassportAcquisition, TicketSettlePassportAcquisition, TicketExpirePassportPath:
		var p PassportExecutionResult
		if err := decodeStrict(r.Result, &p); err != nil {
			return err
		}
		return p.Validate(r.Type)
	case TicketPreparePassportReplacement:
		var p PreparePassportReplacementResult
		if err := decodeStrict(r.Result, &p); err != nil {
			return err
		}
		return p.Validate()
	case TicketCancelPassportPreparation:
		var p CancelPassportPreparationResult
		if err := decodeStrict(r.Result, &p); err != nil {
			return err
		}
		return p.Validate()
	case TicketRequestLockRelease, TicketDismissLockRelease, TicketAcceptLockRelease:
		var result LockReleaseResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("lock release result: %w", err)
		}
		if err := validateUUID("lock release result.request_id", result.RequestID); err != nil {
			return err
		}
		if err := validateUUID("lock release result.repo_id", result.RepoID); err != nil {
			return err
		}
		if err := validateLockReleasePath(result.Path); err != nil {
			return err
		}
		if err := validateObservedLockID(result.ObservedLockID); err != nil {
			return err
		}
		if !validLockReleaseState(result.State) {
			return errors.New("lock release result state is invalid")
		}
		if _, err := time.Parse(time.RFC3339Nano, result.ExpiresAt); err != nil {
			return fmt.Errorf("invalid lock release result expiry: %w", err)
		}
	case TicketListPublicShares:
		var result ListPublicSharesResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("LIST_PUBLIC_SHARES result: %w", err)
		}
		if len(result.Shares) > 1024 {
			return errors.New("LIST_PUBLIC_SHARES result is too large")
		}
		seen := map[string]bool{}
		for _, share := range result.Shares {
			if err := validateUUID("public share summary.channel_id", share.ChannelID); err != nil {
				return err
			}
			if seen[share.ChannelID] {
				return errors.New("LIST_PUBLIC_SHARES result contains duplicate channel")
			}
			seen[share.ChannelID] = true
			if _, err := realmalias.Normalize(share.Alias); err != nil {
				return errors.New("public share summary alias is invalid")
			}
			if share.State != "active" && share.State != "revoked" {
				return errors.New("public share summary state is invalid")
			}
			declaration := PublicShareDeclaration{RepoID: share.RepoID, SourceRoot: share.SourceRoot, Slug: share.Slug, Recipients: share.Recipients, DoNotFollow: share.DoNotFollow, Objects: share.Objects}
			if err := publicmanifest.ValidateInvitationMessage(share.InvitationMessage); err != nil {
				return err
			}
			if err := validatePublicShareDeclaration(declaration); err != nil {
				return fmt.Errorf("public share summary: %w", err)
			}
			if _, err := time.Parse(time.RFC3339Nano, share.UpdatedAt); err != nil {
				return errors.New("public share summary updated_at is invalid")
			}
		}
	case TicketListUploadChannels:
		var result ListUploadChannelsResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("LIST_UPLOAD_CHANNELS result: %w", err)
		}
		if len(result.Channels) > 1024 {
			return errors.New("LIST_UPLOAD_CHANNELS result is too large")
		}
		seen := map[string]bool{}
		for _, item := range result.Channels {
			if err := validateUUID("upload channel summary.channel_id", item.ChannelID); err != nil {
				return err
			}
			if seen[item.ChannelID] {
				return errors.New("LIST_UPLOAD_CHANNELS result contains duplicate channel")
			}
			seen[item.ChannelID] = true
			if err := validateUUID("upload channel summary.authority_repo_id", item.AuthorityRepoID); err != nil {
				return err
			}
			if err := validateUUID("upload channel summary.upload_repo_id", item.UploadRepoID); err != nil {
				return err
			}
			if item.AuthorityRepoID == item.UploadRepoID {
				return errors.New("upload channel summary must not reuse the project repository")
			}
			if _, err := realmalias.Normalize(item.Alias); err != nil {
				return errors.New("upload channel summary alias is invalid")
			}
			if item.State != "active" && item.State != "revoked" {
				return errors.New("upload channel summary state is invalid")
			}
			if err := validateUploadChannelDeclaration(UploadChannelDeclaration{ManageInvitations: true, InvitationMessage: item.InvitationMessage, AuthorityRepoID: item.AuthorityRepoID, Slug: item.Slug, Recipients: item.Recipients, RequireOTP: item.RequireOTP, CollisionPolicy: item.CollisionPolicy}); err != nil {
				return fmt.Errorf("upload channel summary: %w", err)
			}
			if _, err := time.Parse(time.RFC3339Nano, item.UpdatedAt); err != nil {
				return errors.New("upload channel summary updated_at is invalid")
			}
		}
	case TicketCreateUploadChannel, TicketUpdateUploadChannel, TicketRevokeUploadChannel, TicketDeleteUploadChannel:
		var result UploadChannelResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("upload channel result: %w", err)
		}
		if err := validateUUID("upload channel result.channel_id", result.ChannelID); err != nil {
			return err
		}
		if _, err := realmalias.Normalize(result.Alias); err != nil {
			return errors.New("upload channel result alias is invalid")
		}
		if _, err := publicslug.Normalize(result.Slug); err != nil {
			return errors.New("upload channel result slug is invalid")
		}
		if result.RecipientDeliveries < 0 {
			return errors.New("upload channel result recipient_deliveries cannot be negative")
		}
		wantState := "active"
		if r.Type == TicketRevokeUploadChannel {
			wantState = "revoked"
		}
		if r.Type == TicketDeleteUploadChannel {
			wantState = "deleted"
		}
		if result.State != wantState {
			return errors.New("upload channel result state is invalid")
		}
		if r.Type != TicketDeleteUploadChannel {
			if err := validateUUID("upload channel result.upload_repo_id", result.UploadRepoID); err != nil {
				return err
			}
		}
	case TicketListQuarantine:
		var result ListQuarantineResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("LIST_QUARANTINE result: %w", err)
		}
		if len(result.Items) > 4096 || len(result.Purged) > 4096 {
			return errors.New("LIST_QUARANTINE result is too large")
		}
		for _, item := range result.Items {
			if err := validateUUID("quarantine item.upload_id", item.UploadID); err != nil {
				return err
			}
			if item.OriginalName == "" || item.RemainingHours < 0 {
				return errors.New("quarantine item is invalid")
			}
		}
	case TicketHideQuarantine:
		var result HideQuarantineResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("HIDE_QUARANTINE result: %w", err)
		}
		if err := validateUUID("HIDE_QUARANTINE result.upload_id", result.UploadID); err != nil {
			return err
		}
	case TicketFetchQuarantine:
		var result FetchQuarantineResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("FETCH_QUARANTINE result: %w", err)
		}
		if err := validateUUID("FETCH_QUARANTINE result.upload_id", result.UploadID); err != nil {
			return err
		}
		if result.OriginalName == "" || len(result.Payload) > 64<<20 || result.RemainingHours < 0 {
			return errors.New("FETCH_QUARANTINE result is invalid")
		}
	case TicketListShelf:
		var result ListShelfResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("LIST_SHELF result: %w", err)
		}
		if err := validateUUID("LIST_SHELF result.channel_id", result.ChannelID); err != nil {
			return err
		}
		for _, item := range result.Items {
			if err := validateUUID("LIST_SHELF result.items[].upload_id", item.UploadID); err != nil {
				return err
			}
			if item.RepoPath == "" || item.Size < 0 || item.Revision < 0 {
				return errors.New("LIST_SHELF item is invalid")
			}
		}
	case TicketCreatePublicShare, TicketUpdatePublicShare, TicketRevokePublicShare, TicketDeletePublicShare:
		var result PublicShareResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("public share result: %w", err)
		}
		if err := validateUUID("public share result.channel_id", result.ChannelID); err != nil {
			return err
		}
		if _, err := realmalias.Normalize(result.Alias); err != nil {
			return errors.New("public share result alias is invalid")
		}
		if _, err := publicslug.Normalize(result.Slug); err != nil {
			return errors.New("public share result slug is invalid")
		}
		if result.RecipientDeliveries < 0 {
			return errors.New("public share result recipient_deliveries cannot be negative")
		}
		wantState := "active"
		if r.Type == TicketRevokePublicShare {
			wantState = "revoked"
		}
		if r.Type == TicketDeletePublicShare {
			wantState = "deleted"
		}
		if result.State != wantState {
			return errors.New("public share result state is invalid")
		}
		if receipt := result.StateReceipt; receipt != nil {
			if validateUUID("receipt.realm_id", receipt.RealmID) != nil || validateUUID("receipt.repo_id", receipt.RepoID) != nil {
				return errors.New("public share receipt identity is invalid")
			}
			if result.State == "deleted" {
				if receipt.Share != nil {
					return errors.New("deleted share receipt contains a live item")
				}
			} else if receipt.Share == nil || receipt.Share.ChannelID != result.ChannelID || receipt.Share.RepoID != receipt.RepoID || receipt.Share.State != result.State || receipt.Share.Alias != result.Alias || receipt.Share.Slug != result.Slug || receipt.Share.InvitationMessage != "" {
				return errors.New("public share receipt content does not match mutation")
			}
			if share := receipt.Share; share != nil {
				declaration := PublicShareDeclaration{RepoID: share.RepoID, SourceRoot: share.SourceRoot, Slug: share.Slug, Recipients: share.Recipients, DoNotFollow: share.DoNotFollow, Objects: share.Objects}
				if err := validatePublicShareDeclaration(declaration); err != nil {
					return fmt.Errorf("public share receipt: %w", err)
				}
				if _, err := time.Parse(time.RFC3339Nano, share.UpdatedAt); err != nil {
					return errors.New("public share receipt updated_at is invalid")
				}
			}
		}
	case TicketClientDeactivate:
		var result ClientDeactivateResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("CLIENT_DEACTIVATE result: %w", err)
		}
		if result.ServiceRevision < 1 {
			return errors.New("CLIENT_DEACTIVATE result service revision must be positive")
		}
	case TicketRealmRemoveRequest:
		var result RealmRemoveRequestResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("REALM_REMOVE_REQUEST result: %w", err)
		}
		if _, err := time.Parse(time.RFC3339Nano, result.ExpiresAt); err != nil {
			return fmt.Errorf("invalid REALM_REMOVE_REQUEST expiry: %w", err)
		}
		if result.ActiveClientCount < 0 || result.OwnedRepositoryCount < 0 || result.ForeignGrantCount < 0 {
			return errors.New("REALM_REMOVE_REQUEST result counts cannot be negative")
		}
		if _, err := validatePlainEmail(result.AdminContact); err != nil {
			return errors.New("REALM_REMOVE_REQUEST admin contact is invalid")
		}
	case TicketRealmRemoveConfirm:
		var result RealmRemoveConfirmResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("REALM_REMOVE_CONFIRM result: %w", err)
		}
		if result.State != "completed" {
			return errors.New("REALM_REMOVE_CONFIRM result state is invalid")
		}
		if err := validateRealmRecoveryManifest(result.Manifest); err != nil {
			return fmt.Errorf("REALM_REMOVE_CONFIRM recovery manifest: %w", err)
		}
		if result.Manifest.OperationID != r.OperationID {
			return errors.New("REALM_REMOVE_CONFIRM manifest belongs to another operation")
		}
		if _, err := validatePlainEmail(result.AdminContact); err != nil {
			return errors.New("REALM_REMOVE_CONFIRM admin contact is invalid")
		}
	case TicketLoadRepositoryDump:
		var result LoadRepositoryDumpResult
		if err := decodeStrict(r.Result, &result); err != nil {
			return fmt.Errorf("LOAD_REPOSITORY_DUMP result: %w", err)
		}
		if err := validateUUID("LOAD_REPOSITORY_DUMP result.repo_id", result.RepoID); err != nil {
			return err
		}
		if strings.TrimSpace(result.OldUUID) == "" || strings.TrimSpace(result.NewUUID) == "" {
			return errors.New("LOAD_REPOSITORY_DUMP result requires old_uuid and new_uuid")
		}
		if result.OldUUID == result.NewUUID {
			return errors.New("LOAD_REPOSITORY_DUMP result must report a fresh new_uuid")
		}
		if strings.TrimSpace(result.SourceRevisionRange) == "" {
			return errors.New("LOAD_REPOSITORY_DUMP result requires source_revision_range")
		}
		if len(result.ToolVersions) == 0 {
			return errors.New("LOAD_REPOSITORY_DUMP result requires tool_versions")
		}
	}
	return nil
}

func DecodePayload(raw json.RawMessage, dst any) error       { return decodeStrict(raw, dst) }
func DecodeResultPayload(raw json.RawMessage, dst any) error { return decodeStrict(raw, dst) }

func decodeStrict(raw json.RawMessage, dst any) error {
	if len(raw) == 0 {
		return errors.New("payload is required")
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err == nil {
		return errors.New("multiple JSON values")
	} else if !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func validatePublicShareDeclaration(p PublicShareDeclaration) error {
	if !p.ManageInvitations && (p.InvitationMessage != "" || p.ResendInvitations) {
		return errors.New("invitation options require explicit management")
	}
	if p.ResendInvitations && len(p.Recipients) == 0 {
		return errors.New("resend requires a closed share")
	}
	if err := publicmanifest.ValidateInvitationMessage(p.InvitationMessage); err != nil {
		return err
	}
	if err := validateUUID("repo_id", p.RepoID); err != nil {
		return err
	}
	if parsed, _ := uuid.Parse(p.RepoID); parsed.String() != p.RepoID {
		return errors.New("repo_id must be a canonical UUID")
	}
	normalizedSlug, err := publicslug.Normalize(p.Slug)
	if err != nil || normalizedSlug != p.Slug {
		return errors.New("slug must be normalized")
	}
	if p.SourceRoot != "." {
		if err := validatePublicSharePath("source_root", p.SourceRoot); err != nil {
			return err
		}
	}
	if len(p.Recipients) > 256 {
		return errors.New("recipients exceeds 256 addresses")
	}
	if len(p.Recipients) > 0 && p.PasswordHash != "" {
		return errors.New("closed share cannot carry a shared password")
	}
	if p.PasswordHash != "" {
		if len(p.PasswordHash) > 512 || publicmanifest.ValidatePasswordVerifier(p.PasswordHash) != nil {
			return errors.New("password_hash is not a bounded Argon2id verifier")
		}
	}
	seenRecipients := map[string]bool{}
	for _, raw := range p.Recipients {
		email, err := validatePlainEmail(raw)
		if err != nil {
			return errors.New("recipient address is invalid")
		}
		key := strings.ToLower(email)
		if seenRecipients[key] {
			return errors.New("recipient list contains duplicate address")
		}
		seenRecipients[key] = true
	}
	if p.DoNotFollow != nil && *p.DoNotFollow < 1 {
		return errors.New("do-not-follow must be at least 1")
	}
	if len(p.Objects) > 4096 {
		return errors.New("object_map must contain at most 4096 objects")
	}
	seenObjects := map[string]bool{}
	rootPrefix := p.SourceRoot + "/"
	for i, object := range p.Objects {
		if len(object.PublicID) < 16 || len(object.PublicID) > 64 {
			return fmt.Errorf("object_map[%d].public_id has invalid length", i)
		}
		for _, ch := range object.PublicID {
			if (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') {
				return fmt.Errorf("object_map[%d].public_id is invalid", i)
			}
		}
		if seenObjects[object.PublicID] {
			return errors.New("object_map contains duplicate public_id")
		}
		seenObjects[object.PublicID] = true
		if err := validatePublicSharePath(fmt.Sprintf("object_map[%d].repo_path", i), object.RepoPath); err != nil {
			return err
		}
		if p.SourceRoot != "." && !strings.HasPrefix(object.RepoPath, rootPrefix) {
			return fmt.Errorf("object_map[%d].repo_path is outside source_root", i)
		}
		if strings.TrimSpace(object.DisplayName) == "" || len(object.DisplayName) > 512 || strings.ContainsAny(object.DisplayName, "\x00\r\n") {
			return fmt.Errorf("object_map[%d].display_name is invalid", i)
		}
		if object.Size != nil && *object.Size < 0 {
			return fmt.Errorf("object_map[%d].size is invalid", i)
		}
	}
	return nil
}

func validateUploadChannelDeclaration(p UploadChannelDeclaration) error {
	if !p.ManageInvitations && (p.InvitationMessage != "" || p.ResendInvitations) {
		return errors.New("invitation options require explicit support")
	}
	if err := publicmanifest.ValidateInvitationMessage(p.InvitationMessage); err != nil {
		return err
	}
	if err := validateUUID("authority_repo_id", p.AuthorityRepoID); err != nil {
		return err
	}
	normalizedSlug, err := publicslug.Normalize(p.Slug)
	if err != nil || normalizedSlug != p.Slug {
		return errors.New("slug must be normalized")
	}
	if len(p.Recipients) == 0 {
		return errors.New("upload channel requires a recipient list")
	}
	if len(p.Recipients) > 256 {
		return errors.New("recipients exceeds 256 addresses")
	}
	seen := map[string]bool{}
	for _, raw := range p.Recipients {
		email, err := validatePlainEmail(raw)
		if err != nil {
			return errors.New("recipient address is invalid")
		}
		key := strings.ToLower(email)
		if seen[key] {
			return errors.New("recipient list contains duplicate address")
		}
		seen[key] = true
	}
	policy := p.CollisionPolicy
	if policy == "" {
		policy = string(publicmanifest.CollisionDeny)
	}
	if publicmanifest.CollisionPolicy(policy) != publicmanifest.CollisionDeny {
		return errors.New("collision_policy must be deny")
	}
	return nil
}

func validatePublicSharePath(field, value string) error {
	if value == "" || value != strings.TrimSpace(value) || strings.HasPrefix(value, "/") || strings.ContainsAny(value, "\\\x00") || strings.Contains(value, "//") {
		return fmt.Errorf("%s is not a canonical repository-relative path", field)
	}
	for _, segment := range strings.Split(value, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf("%s contains a relative segment", field)
		}
	}
	return nil
}

func validateLockReleasePath(value string) error {
	if err := validatePublicSharePath("lock release path", value); err != nil {
		return err
	}
	if len(value) > 4096 || strings.ContainsAny(value, "\r\n") {
		return errors.New("lock release path is too long or contains a line break")
	}
	return nil
}

func validateObservedLockID(value string) error {
	if value == "" || len(value) > 2048 || value != strings.TrimSpace(value) || strings.ContainsAny(value, "\x00\r\n") {
		return errors.New("observed_lock_id is invalid")
	}
	return nil
}

func validLockReleaseState(value string) bool {
	switch value {
	case "pending", "dismissed", "accepted", "lock_gone", "expired", "stale":
		return true
	default:
		return false
	}
}

func validateUUID(field, value string) error {
	if _, err := uuid.Parse(value); err != nil {
		return fmt.Errorf("%s must be UUID: %w", field, err)
	}
	return nil
}

func validatePlainEmail(value string) (string, error) {
	value = strings.TrimSpace(value)
	if len(value) == 0 || len(value) > 254 || strings.ContainsAny(value, "<>\r\n\t ") {
		return "", errors.New("must be a plain mailbox address")
	}
	at := strings.LastIndexByte(value, '@')
	if at <= 0 || at == len(value)-1 || strings.Count(value, "@") != 1 {
		return "", errors.New("must be a plain mailbox address")
	}
	return value, nil
}

func validRealmRemovalOTP(value string) bool {
	value = strings.TrimSpace(value)
	if len(value) < 12 || len(value) > 64 {
		return false
	}
	for _, r := range value {
		if !(r >= 'A' && r <= 'Z') && !(r >= '2' && r <= '7') {
			return false
		}
	}
	return true
}

func validateRecoveryPublicKey(value string) error {
	key, comment, options, rest, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(value)))
	if err != nil || key.Type() != ssh.KeyAlgoED25519 || comment != "" || len(options) != 0 || len(strings.TrimSpace(string(rest))) != 0 {
		return errors.New("must be one comment-free Ed25519 public key")
	}
	return nil
}

func validateRealmRecoveryManifest(manifest RealmRecoveryManifest) error {
	if manifest.Schema != "filees.realm-recovery-manifest/v1" {
		return errors.New("schema is invalid")
	}
	if err := validateUUID("operation_id", manifest.OperationID); err != nil {
		return err
	}
	if err := validateUUID("realm_id", manifest.RealmID); err != nil {
		return err
	}
	if manifest.CreatedAt.IsZero() || manifest.DownloadUntil.Before(manifest.CreatedAt) || manifest.AdminGraceUntil.Before(manifest.DownloadUntil) {
		return errors.New("retention is invalid")
	}
	seen := map[string]bool{}
	for _, archive := range manifest.Archives {
		if validateUUID("archive_id", archive.ArchiveID) != nil || validateUUID("repo_id", archive.RepoID) != nil || seen[archive.ArchiveID] || archive.Size < 0 || archive.Size > 1<<50 || len(archive.SHA256) != sha256.Size*2 {
			return errors.New("archive is invalid")
		}
		if _, err := hex.DecodeString(archive.SHA256); err != nil {
			return errors.New("archive digest is invalid")
		}
		seen[archive.ArchiveID] = true
	}
	return nil
}
