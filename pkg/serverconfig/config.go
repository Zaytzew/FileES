package serverconfig

import (
	"bytes"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"filees/pkg/activation"
	"filees/pkg/clientview"
	"filees/pkg/onboarding"
	"filees/pkg/realmbranding"
	"filees/pkg/repositoryurl"
	"filees/pkg/smtpsubmit"
	"filees/public-shares/storage"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
)

const Schema = "filees.server-toolchain/v2"

// GalleryFile admits one operator-selected realm in a preview build only.
type GalleryFile struct {
	ViewRoot string `json:"view_root,omitempty"`
	Enabled  bool   `json:"enabled"`
	RealmID  string `json:"realm_id"`
	MaxCut   string `json:"max_cut"`
}

var galleryReaderBuilt bool // set only alongside the preview SSH entry point

// GalleryViewRoot selects only a dedicated directory. A misplaced option
// must not turn a private service directory into a reader-visible one.
func (c Config) GalleryViewRoot() (string, error) {
	if c.Gallery == nil {
		return "", fmt.Errorf("Gallery is not configured")
	}
	root := c.Gallery.ViewRoot
	if root == "" {
		root = filepath.Join(c.Repositories.ResultsRoot, "gallery-view")
	}
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || filepath.Base(root) != "gallery-view" {
		return "", fmt.Errorf("Gallery view_root must be an absolute dedicated gallery-view directory")
	}
	if r := c.Repositories.ResultsRoot; r != "" && (root == r || strings.HasPrefix(r, root+string(filepath.Separator)) || (strings.HasPrefix(root, r+string(filepath.Separator)) && root != filepath.Join(r, "gallery-view"))) {
		return "", fmt.Errorf("Gallery view_root overlaps private results")
	}
	for _, private := range []string{c.Activation.Root, c.Activation.ServiceRepository, c.Activation.ServiceWorkingCopy, c.Repositories.Root} {
		if private != "" && (root == private || strings.HasPrefix(root, private+string(filepath.Separator)) || strings.HasPrefix(private, root+string(filepath.Separator))) {
			return "", fmt.Errorf("Gallery view_root overlaps a private directory")
		}
	}
	return root, nil
}

type File struct {
	Schema               string               `json:"schema"`
	DisplayName          string               `json:"display_name"`
	Root                 string               `json:"root"`
	OTPPepperFile        string               `json:"otp_pepper_file"`
	OperationTTL         string               `json:"operation_ttl"`
	OTPAttempts          int                  `json:"otp_attempts"`
	ReversePortFirst     uint16               `json:"reverse_port_first"`
	ReversePortLast      uint16               `json:"reverse_port_last"`
	WorkerPrivateKeyFile string               `json:"worker_private_key_file,omitempty"`
	WorkerPublicKeyFile  string               `json:"worker_public_key_file,omitempty"`
	Activation           ActivationFile       `json:"activation,omitempty"`
	Repositories         RepositoryFile       `json:"repositories,omitempty"`
	Invitation           InvitationFile       `json:"invitation,omitempty"`
	SMTP                 SMTPFile             `json:"smtp"`
	PublicShares         PublicSharesFile     `json:"public_shares,omitempty"`
	Gallery              *GalleryFile         `json:"gallery,omitempty"`
	Upload               UploadFile           `json:"upload,omitempty"`
	Mobile               MobileFile           `json:"mobile,omitempty"`
	OperatorBranding     OperatorBrandingFile `json:"operator_branding,omitempty"`
	Demo                 *DemoFile            `json:"demo,omitempty"`
}

// DemoFile turns a server into a demonstration server. Its presence enables
// the whole policy of implementation notes (not distributed): one
// activation per realm, no access across realms, and realms deleted without
// archives once RealmTTL has passed since their activation.
type DemoFile struct {
	RealmTTL string `json:"realm_ttl"`
	// PhoneRealmTTL, when set, offers the phone demo of
	// implementation notes (not distributed) Absent means no phone demo.
	PhoneRealmTTL string `json:"phone_realm_ttl,omitempty"`
}

// MaxDemoRealmTTL is the owner's ceiling for how long a demo realm may live.
const MaxDemoRealmTTL = 120 * time.Minute

// MaxDemoPhoneRealmTTL keeps a phone realm shorter than the record that refuses
// its installation afterwards (onboarding.DemoRecordRetention).
const MaxDemoPhoneRealmTTL = 14 * 24 * time.Hour

// DemoPolicy is the resolved DemoFile; the zero value is an ordinary server.
type DemoPolicy struct {
	Enabled  bool
	RealmTTL time.Duration
	// RealmQuota is the space every demo realm is entitled to.
	RealmQuota int64
	// AddressBlock is how long a client address stays refused after its demo
	// realm expired. The installation is refused for as long as the demo
	// server keeps the record (onboarding.DemoRecordRetention).
	AddressBlock time.Duration
	// PhoneRealmTTL is zero unless the server offers the phone demo.
	PhoneRealmTTL   time.Duration
	PhoneRealmQuota int64
	// PhoneRealmLimit bounds live phone realms, so a flood of invented
	// installations cannot take the space of the desktop demo.
	PhoneRealmLimit int
	// PhoneAddressLimit bounds live phone realms of one client address.
	PhoneAddressLimit int
}

// The owner's fixed demo limits (implementation notes (not distributed)).
const (
	DemoRealmQuota        int64 = 1 << 30
	DemoAddressBlock            = 24 * time.Hour
	DemoPhoneRealmQuota   int64 = 100 << 20
	DemoPhoneRealmLimit         = 20
	DemoPhoneAddressLimit       = 3
)

// Expired reports whether a realm activated at activatedAt is past its TTL.
func (p DemoPolicy) Expired(activatedAt time.Time, phone bool, now time.Time) bool {
	return p.Enabled && !now.Before(activatedAt.Add(p.TTL(phone)))
}

// TTL answers how long a realm of this kind lives. A phone realm outlives a
// policy that later stopped offering the phone demo by the ordinary TTL only.
func (p DemoPolicy) TTL(phone bool) time.Duration {
	if phone && p.PhoneRealmTTL > 0 {
		return p.PhoneRealmTTL
	}
	return p.RealmTTL
}

func resolveDemo(file File) (DemoPolicy, error) {
	if file.Demo == nil {
		return DemoPolicy{}, nil
	}
	ttl, err := time.ParseDuration(strings.TrimSpace(file.Demo.RealmTTL))
	if err != nil || ttl < time.Minute || ttl > MaxDemoRealmTTL {
		return DemoPolicy{}, fmt.Errorf("demo realm_ttl must be a duration from 1m to %s", MaxDemoRealmTTL)
	}
	// An expired demo realm is deleted to zero. A retention window would keep
	// dumps nobody is ever offered, so it has to be stated as zero, not implied.
	if file.Repositories.DeletionRetentionDays == nil || *file.Repositories.DeletionRetentionDays != 0 {
		return DemoPolicy{}, errors.New("demo requires repositories deletion_retention_days set to 0")
	}
	policy := DemoPolicy{Enabled: true, RealmTTL: ttl, RealmQuota: DemoRealmQuota, AddressBlock: DemoAddressBlock}
	if phone := strings.TrimSpace(file.Demo.PhoneRealmTTL); phone != "" {
		phoneTTL, err := time.ParseDuration(phone)
		if err != nil || phoneTTL < time.Minute || phoneTTL > MaxDemoPhoneRealmTTL {
			return DemoPolicy{}, fmt.Errorf("demo phone_realm_ttl must be a duration from 1m to %s", MaxDemoPhoneRealmTTL)
		}
		policy.PhoneRealmTTL, policy.PhoneRealmQuota = phoneTTL, DemoPhoneRealmQuota
		policy.PhoneRealmLimit, policy.PhoneAddressLimit = DemoPhoneRealmLimit, DemoPhoneAddressLimit
	}
	return policy, nil
}

// OperatorBrandingFile is the server-wide identity used where a message
// cannot yet carry any one realm's own branding (onboarding mail is sent
// before a device has a realm relationship at all, and one server can host
// many realms with different individual brands). LeadingColor/LogoFile
// mirror realmbranding.Branding's two properties; when LogoFile is empty
// this falls back to the filees:space mark and product accent color
// (onboarding.DefaultBranding), not to "no logo".
type OperatorBrandingFile struct {
	LeadingColor string `json:"leading_color,omitempty"`
	LogoFile     string `json:"logo_file,omitempty"`
}

type UploadFile struct {
	MaxTrashSize int64    `json:"max_trash_size,omitempty"`
	IntakeRoot   string   `json:"intake_root,omitempty"`
	TrashRoot    string   `json:"trash_root,omitempty"`
	AVCommand    []string `json:"av_command,omitempty"`
}

// MobileFile controls only the hosting-side workspace of mobile capture.
// Empty TempRoot preserves the legacy process TMPDIR for existing installs.
type MobileFile struct {
	TempRoot         string `json:"temp_root,omitempty"`
	MaxDownloadSize  int64  `json:"max_download_size,omitempty"`
	MaxReadSpoolSize int64  `json:"max_read_spool_size,omitempty"`
}

type PublicSharesFile struct {
	CleanupInterval        string `json:"cleanup_interval,omitempty"`
	Enabled                bool   `json:"enabled,omitempty"`
	BaseURL                string `json:"base_url,omitempty"`
	StateRoot              string `json:"state_root,omitempty"`
	FrostKeyFile           string `json:"frost_key_file,omitempty"`
	AuthorityStagingRoot   string `json:"authority_staging_root,omitempty"`
	BackchannelNetwork     string `json:"backchannel_network,omitempty"`
	BackchannelAddress     string `json:"backchannel_address,omitempty"`
	BackchannelSocketGroup string `json:"backchannel_socket_group,omitempty"`
	MaxLeafSize            int64  `json:"max_size,omitempty"`
	MaxChannelsPerRealm    int    `json:"max_channels_per_realm,omitempty"`
	PasswordRequired       bool   `json:"password_required,omitempty"`
	// Recipient OTP queue attempts per invitation and per channel in any 24 hours.
	// Zero keeps the defaults (5 and 50).
	RecipientOTPSendsPerInvitation int `json:"recipient_otp_sends_per_invitation,omitempty"`
	RecipientOTPSendsPerChannel    int `json:"recipient_otp_sends_per_channel,omitempty"`
}

// InvitationFile contains the public, pinned bootstrap profile that is
// embedded in each administrator-issued invitation.
type InvitationFile struct {
	ServerID      string `json:"server_id,omitempty"`
	ServerAddress string `json:"server_address,omitempty"`
	KnownHost     string `json:"known_host,omitempty"`
}

type ActivationFile struct {
	Root               string `json:"root"`
	SessionRoot        string `json:"session_root,omitempty"`
	AuthorizedKeysFile string `json:"authorized_keys_file"`
	AuthzFile          string `json:"authz_file"`
	ServiceWorkingCopy string `json:"service_working_copy"`
	ServiceRepository  string `json:"service_repository"`
	RepositoryName     string `json:"repository_name"`
	ClientEntryPath    string `json:"client_entry_path"`
	MobileEntryPath    string `json:"mobile_entry_path,omitempty"`
	SVNBinary          string `json:"svn_binary"`
	SVNServeBinary     string `json:"svnserve_binary"`
}
type RepositoryFile struct {
	Root                string `json:"root,omitempty"`
	ResultsRoot         string `json:"results_root,omitempty"`
	WhaleRoot           string `json:"whale_root,omitempty"`
	DataAuthzFile       string `json:"data_authz_file,omitempty"`
	SVNAdminBinary      string `json:"svnadmin_binary,omitempty"`
	SVNLookBinary       string `json:"svnlook_binary,omitempty"`
	SVNDumpFilterBinary string `json:"svndumpfilter_binary,omitempty"`
	URLPrefix           string `json:"url_prefix,omitempty"`
	DeletionArchiveRoot string `json:"deletion_archive_root,omitempty"`
	// RotationArchiveRoot is where a rotated repository generation is frozen.
	// It has to sit on the same filesystem as the repositories root, because
	// the swap is a rename - internal/svnrotate refuses otherwise rather than
	// copying tens of gigabytes silently.
	RotationArchiveRoot string `json:"rotation_archive_root,omitempty"`
	// LoadSpoolRoot holds LOAD_REPOSITORY_DUMP's intermediate streams (the
	// extracted carrier, the filtered stream, the keep_last_revisions
	// scratch). Empty means a load-spool directory in results_root. An
	// explicit path may put intermediates on another filesystem; the final
	// generation and its rotation archive must still share a filesystem.
	// Prepare an explicit root with service-account permissions before use;
	// OpenBSD must unveil the existing directory, not a future file name.
	LoadSpoolRoot string `json:"load_spool_root,omitempty"`
	// MaxDumpSize caps the carrier and each intermediate dump stream in bytes;
	// zero disables the cap. This is not an FSFS or aggregate spool quota.
	MaxDumpSize           int64  `json:"max_dump_size,omitempty"`
	DeletionRetentionDays *int   `json:"deletion_retention_days,omitempty"`
	RecoveryAdminContact  string `json:"recovery_admin_contact"`
	DataErasureMaxDays    *int   `json:"data_erasure_max_days,omitempty"`
}

// EffectiveWhaleRoot keeps existing installations compatible while allowing
// large operational payloads to live on a capacity filesystem separate from
// the small repository-control journal.
func (repository RepositoryFile) EffectiveWhaleRoot() string {
	if repository.WhaleRoot != "" {
		return filepath.Clean(repository.WhaleRoot)
	}
	return filepath.Join(repository.ResultsRoot, "whale")
}

// EffectiveLoadSpoolRoot keeps installations without load_spool_root on the
// results root they already unveil for the repository worker.
func (repository RepositoryFile) EffectiveLoadSpoolRoot() string {
	if repository.LoadSpoolRoot != "" {
		return filepath.Clean(repository.LoadSpoolRoot)
	}
	return filepath.Join(repository.ResultsRoot, "load-spool")
}

// EffectiveSVNLookBinary returns the configured svnlook path, or — since
// svnlook always ships alongside svnadmin in the same SVN distribution — the
// sibling of SVNAdminBinary if left unconfigured, so existing server.json
// files keep working without an admin edit.
func (repository RepositoryFile) EffectiveSVNLookBinary() string {
	if repository.SVNLookBinary != "" {
		return repository.SVNLookBinary
	}
	if repository.SVNAdminBinary == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(repository.SVNAdminBinary), "svnlook")
}

// EffectiveSVNDumpFilterBinary mirrors EffectiveSVNLookBinary for svndumpfilter.
func (repository RepositoryFile) EffectiveSVNDumpFilterBinary() string {
	if repository.SVNDumpFilterBinary != "" {
		return repository.SVNDumpFilterBinary
	}
	if repository.SVNAdminBinary == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(repository.SVNAdminBinary), "svndumpfilter")
}

func (repository RepositoryFile) EffectiveSVNMuccBinary() string {
	if repository.SVNAdminBinary == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(repository.SVNAdminBinary), "svnmucc")
}

func (repository RepositoryFile) EffectiveDeletionRetentionDays() int {
	if repository.DeletionRetentionDays == nil {
		return 30
	}
	return *repository.DeletionRetentionDays
}

func (repository RepositoryFile) EffectiveDataErasureMaxDays() int {
	if repository.DataErasureMaxDays == nil {
		return 90
	}
	return *repository.DataErasureMaxDays
}

type SMTPFile struct {
	Address         string `json:"address"`
	ServerName      string `json:"server_name,omitempty"`
	ClientName      string `json:"client_name,omitempty"`
	From            string `json:"from"`
	MessageIDDomain string `json:"message_id_domain"`
	Username        string `json:"username,omitempty"`
	PasswordFile    string `json:"password_file,omitempty"`
	TLS             string `json:"tls"`
	CAFile          string `json:"ca_file,omitempty"`
	ConnectTimeout  string `json:"connect_timeout,omitempty"`
	CommandTimeout  string `json:"command_timeout,omitempty"`
}

type Config struct {
	Path                 string
	ServerID             string
	ServerDisplayName    string
	Root                 string
	OTPPepperFile        string
	Onboarding           onboarding.Options
	SMTP                 smtpsubmit.Config
	SMTPFrom             string
	MessageIDDomain      string
	SMTPPasswordFile     string
	SMTPCAFile           string
	WorkerPrivateKeyFile string
	WorkerPublicKeyFile  string
	WorkerPublicKey      string
	WorkerSigner         ssh.Signer
	Activation           activation.Config
	Repositories         RepositoryFile
	Invitation           InvitationFile
	PublicShares         PublicSharesFile
	Gallery              *GalleryFile
	PublicShareFrostKey  []byte
	Upload               UploadFile
	Mobile               MobileFile
	OperatorBranding     realmbranding.Branding
	Demo                 DemoPolicy
}

type Secrets uint8

const (
	SecretOTP Secrets = 1 << iota
	SecretSMTP
	SecretWorker
	SecretWorkerPublic
	SecretActivation
	SecretPublicShares
)

// Load retains the original full onboarding configuration contract.
func Load(path string) (Config, error) { return LoadFor(path, SecretOTP) }

func LoadMail(path string) (Config, error) { return LoadFor(path, SecretSMTP) }

// LoadFor reads only secrets required by the selected tool. Paths and all
// non-secret configuration are still validated strictly.
func LoadFor(path string, secrets Secrets) (Config, error) { return load(path, secrets) }

func load(path string, secrets Secrets) (Config, error) {
	if !filepath.IsAbs(path) {
		return Config{}, errors.New("server toolchain config path must be absolute")
	}
	if err := requireRegularNotWritable(path); err != nil {
		return Config{}, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	if len(raw) > 64*1024 {
		return Config{}, errors.New("server toolchain config exceeds 64 KiB")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var file File
	if err := decoder.Decode(&file); err != nil {
		return Config{}, fmt.Errorf("decode server toolchain config: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return Config{}, errors.New("decode server toolchain config: trailing JSON value")
	}
	if file.Schema != Schema {
		return Config{}, fmt.Errorf("unsupported server toolchain schema %q", file.Schema)
	}
	if err := repositoryurl.ValidatePrefix(file.Repositories.URLPrefix); err != nil {
		return Config{}, fmt.Errorf("repositories.url_prefix: %w", err)
	}
	for label, value := range map[string]string{"root": file.Root, "otp_pepper_file": file.OTPPepperFile} {
		if !filepath.IsAbs(value) {
			return Config{}, fmt.Errorf("%s must be absolute", label)
		}
	}
	if file.WorkerPrivateKeyFile != "" && !filepath.IsAbs(file.WorkerPrivateKeyFile) {
		return Config{}, errors.New("worker_private_key_file must be absolute")
	}
	if file.WorkerPublicKeyFile != "" && !filepath.IsAbs(file.WorkerPublicKeyFile) {
		return Config{}, errors.New("worker_public_key_file must be absolute")
	}
	// Validated unconditionally rather than only when partly filled in. The
	// block carries the pinned host key that makes an invitation trustworthy,
	// and a server without it cannot onboard anyone - so accepting its absence
	// let a config pass every check and then fail at `ticket create`, which is
	// the worst moment to discover it. An invitation with a bad profile was
	// never issuable (EncodeInvitation validates), so this moves the refusal
	// earlier rather than closing a hole.
	probe := onboarding.Invitation{Schema: onboarding.InvitationSchema, Token: strings.Repeat("A", 43), ServerID: file.Invitation.ServerID, ServerAddress: file.Invitation.ServerAddress, KnownHost: file.Invitation.KnownHost}
	if err := probe.Validate(); err != nil {
		return Config{}, fmt.Errorf("invitation profile: %w (the invitation block is required; it carries the pinned host key)", err)
	}
	serverDisplayName := file.DisplayName
	if err := clientview.ValidateServerDisplayName(serverDisplayName); err != nil {
		return Config{}, fmt.Errorf("display_name: %w", err)
	}
	activationConfig := activation.Config{
		ServerDisplayName: serverDisplayName,
		Root:              file.Activation.Root, SessionRoot: file.Activation.SessionRoot, AuthorizedKeysFile: file.Activation.AuthorizedKeysFile,
		AuthzFile: file.Activation.AuthzFile, DataAuthzFile: file.Repositories.DataAuthzFile, ServiceWorkingCopy: file.Activation.ServiceWorkingCopy,
		ServiceRepository: file.Activation.ServiceRepository,
		RepositoryName:    file.Activation.RepositoryName, ClientEntryPath: file.Activation.ClientEntryPath,
		MobileEntryPath: file.Activation.MobileEntryPath,
		SVNBinary:       file.Activation.SVNBinary, SVNServeBinary: file.Activation.SVNServeBinary,
	}
	if galleryReaderBuilt && file.Gallery != nil && file.Gallery.Enabled {
		u, e := uuid.Parse(file.Gallery.RealmID)
		budget, d := time.ParseDuration(file.Gallery.MaxCut)
		if e == nil && u != uuid.Nil && u.String() == file.Gallery.RealmID && d == nil && budget > 0 {
			activationConfig.GalleryReaderRealm = file.Gallery.RealmID
		}
	}
	demo, err := resolveDemo(file)
	if err != nil {
		return Config{}, err
	}
	activationConfig.SingleActivationPerRealm = demo.Enabled
	if demo.Enabled {
		activationConfig.DemoRealmTTL = demo.RealmTTL
		activationConfig.DemoPhoneRealmTTL = demo.PhoneRealmTTL
	}
	if secrets&SecretActivation != 0 {
		if _, err := activation.New(activationConfig, nil); err != nil {
			return Config{}, err
		}
		if err := requireRegularNotWritable(activationConfig.SVNBinary); err != nil {
			return Config{}, fmt.Errorf("activation svn_binary: %w", err)
		}
		if err := requireRegularNotWritable(activationConfig.SVNServeBinary); err != nil {
			return Config{}, fmt.Errorf("activation svnserve_binary: %w", err)
		}
	}
	workerPublicKey := ""
	if secrets&SecretWorkerPublic != 0 {
		if file.WorkerPublicKeyFile == "" {
			return Config{}, errors.New("worker_public_key_file is required for onboarding")
		}
		if err := requireRegularNotWritable(file.WorkerPublicKeyFile); err != nil {
			return Config{}, fmt.Errorf("worker public key: %w", err)
		}
		raw, err := os.ReadFile(file.WorkerPublicKeyFile)
		if err != nil || len(raw) > 16*1024 {
			return Config{}, errors.New("worker public key cannot be read or is oversized")
		}
		key, _, options, rest, err := ssh.ParseAuthorizedKey(bytes.TrimSpace(raw))
		if err != nil || key.Type() != ssh.KeyAlgoED25519 || len(options) != 0 || len(bytes.TrimSpace(rest)) != 0 {
			return Config{}, errors.New("worker public key must contain one Ed25519 authorized key")
		}
		workerPublicKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	}
	var workerSigner ssh.Signer
	if secrets&SecretWorker != 0 {
		if file.WorkerPrivateKeyFile == "" {
			return Config{}, errors.New("worker_private_key_file is required for deploy worker")
		}
		workerRaw, err := readPrivateSecret(file.WorkerPrivateKeyFile)
		if err != nil {
			return Config{}, fmt.Errorf("worker private key: %w", err)
		}
		workerSigner, err = ssh.ParsePrivateKey(workerRaw)
		if err != nil || workerSigner.PublicKey().Type() != ssh.KeyAlgoED25519 {
			return Config{}, errors.New("worker private key must be an unencrypted Ed25519 OpenSSH key")
		}
	}
	ttl, err := time.ParseDuration(file.OperationTTL)
	if err != nil || ttl <= 0 {
		return Config{}, errors.New("operation_ttl must be a positive duration")
	}
	var pepper []byte
	if secrets&SecretOTP != 0 {
		pepperRaw, err := readPrivateSecret(file.OTPPepperFile)
		if err != nil {
			return Config{}, fmt.Errorf("OTP pepper: %w", err)
		}
		pepper, err = base64.StdEncoding.DecodeString(string(pepperRaw))
		if err != nil || len(pepper) < 32 {
			return Config{}, errors.New("OTP pepper file must contain base64 for at least 32 bytes")
		}
	}
	var publicShareFrostKey []byte
	if file.PublicShares.Enabled && secrets&SecretPublicShares != 0 {
		keyRaw, err := readPrivateSecret(file.PublicShares.FrostKeyFile)
		if err != nil {
			return Config{}, fmt.Errorf("public share frost key: %w", err)
		}
		publicShareFrostKey, err = base64.StdEncoding.DecodeString(string(keyRaw))
		if err != nil || len(publicShareFrostKey) < 32 {
			return Config{}, errors.New("public share frost key must contain base64 for at least 32 bytes")
		}
	}
	connectTimeout, err := optionalDuration(file.SMTP.ConnectTimeout, 10*time.Second)
	if err != nil {
		return Config{}, fmt.Errorf("SMTP connect_timeout: %w", err)
	}
	commandTimeout, err := optionalDuration(file.SMTP.CommandTimeout, 30*time.Second)
	if err != nil {
		return Config{}, fmt.Errorf("SMTP command_timeout: %w", err)
	}
	from, err := onboarding.CanonicalEmail(file.SMTP.From)
	if err != nil {
		return Config{}, fmt.Errorf("SMTP from: %w", err)
	}
	password := ""
	if file.SMTP.Username != "" || file.SMTP.PasswordFile != "" {
		if file.SMTP.Username == "" || !filepath.IsAbs(file.SMTP.PasswordFile) {
			return Config{}, errors.New("SMTP username requires an absolute password_file and vice versa")
		}
		if secrets&SecretSMTP != 0 {
			secret, err := readPrivateSecret(file.SMTP.PasswordFile)
			if err != nil {
				return Config{}, fmt.Errorf("SMTP password: %w", err)
			}
			password = string(secret)
		}
	}
	var pool *x509.CertPool
	if file.SMTP.CAFile != "" {
		if !filepath.IsAbs(file.SMTP.CAFile) {
			return Config{}, errors.New("SMTP ca_file must be absolute")
		}
		if secrets&SecretSMTP != 0 {
			pool, err = x509.SystemCertPool()
			if err != nil || pool == nil {
				pool = x509.NewCertPool()
			}
			pemBytes, err := os.ReadFile(file.SMTP.CAFile)
			if err != nil {
				return Config{}, fmt.Errorf("SMTP CA: %w", err)
			}
			if !pool.AppendCertsFromPEM(pemBytes) {
				return Config{}, errors.New("SMTP ca_file contains no certificates")
			}
		}
	} else if secrets&SecretSMTP != 0 {
		pool, err = x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
	}
	if strings.TrimSpace(file.Repositories.RecoveryAdminContact) == "" {
		file.Repositories.RecoveryAdminContact = file.SMTP.From
	}
	// Gated the same way as the SMTP password/CA above: onboarding.RenderMail
	// (internal/servertool/mail.go) is OperatorBranding's only reader, and
	// resolving it means reading logo_file off disk. Doing that
	// unconditionally for every tool that loads server.json broke every
	// sandboxed session that re-loads config after unveil is already locked
	// (filees-client-entry's ClientControlCommand child, filees-worker
	// deploy, ...) with a misleading ENOENT on an operator's logo_file none
	// of those profiles have any reason to unveil - confirmed live on
	// cloud.atmprojekt.pl: repository creation and realm-alias claim both
	// failed with "operator_branding: logo_file: lstat ...: no such file or
	// directory" the moment a custom logo_file was configured, in sessions
	// that never touch mail at all.
	var operatorBranding realmbranding.Branding
	if secrets&SecretSMTP != 0 {
		operatorBranding, err = resolveOperatorBranding(file.OperatorBranding)
		if err != nil {
			return Config{}, fmt.Errorf("operator_branding: %w", err)
		}
	}
	config := Config{
		Path: path, Root: filepath.Clean(file.Root), ServerID: file.Invitation.ServerID, ServerDisplayName: serverDisplayName, OTPPepperFile: file.OTPPepperFile, SMTPFrom: from,
		MessageIDDomain:  strings.ToLower(strings.TrimSpace(file.SMTP.MessageIDDomain)),
		SMTPPasswordFile: file.SMTP.PasswordFile, SMTPCAFile: file.SMTP.CAFile,
		WorkerPrivateKeyFile: file.WorkerPrivateKeyFile, WorkerSigner: workerSigner,
		WorkerPublicKeyFile: file.WorkerPublicKeyFile, WorkerPublicKey: workerPublicKey,
		Invitation:   file.Invitation,
		PublicShares: file.PublicShares, PublicShareFrostKey: publicShareFrostKey,
		Gallery:          file.Gallery,
		Upload:           file.Upload,
		Mobile:           file.Mobile,
		OperatorBranding: operatorBranding,
		Activation:       activationConfig,
		Repositories:     file.Repositories,
		Demo:             demo,
		Onboarding:       onboarding.Options{OTPPepper: pepper, OperationTTL: ttl, OTPAttempts: file.OTPAttempts, ReversePortFirst: file.ReversePortFirst, ReversePortLast: file.ReversePortLast},
		SMTP:             smtpsubmit.Config{Address: file.SMTP.Address, ServerName: file.SMTP.ServerName, ClientName: file.SMTP.ClientName, Username: file.SMTP.Username, Password: password, TLSMode: smtpsubmit.TLSMode(file.SMTP.TLS), RootCAs: pool, ConnectTimeout: connectTimeout, CommandTimeout: commandTimeout},
	}
	if config.Repositories.EffectiveDeletionRetentionDays() < 0 {
		return Config{}, errors.New("repositories deletion_retention_days cannot be negative")
	}
	if days := config.Repositories.EffectiveDataErasureMaxDays(); days <= 0 || days > 3650 {
		return Config{}, errors.New("repositories data_erasure_max_days must be between 1 and 3650")
	}
	if config.Repositories.DeletionArchiveRoot != "" && !filepath.IsAbs(config.Repositories.DeletionArchiveRoot) {
		return Config{}, errors.New("repositories deletion_archive_root must be absolute")
	}
	if config.Repositories.RotationArchiveRoot != "" && !filepath.IsAbs(config.Repositories.RotationArchiveRoot) {
		return Config{}, errors.New("repositories rotation_archive_root must be absolute")
	}
	if config.Repositories.WhaleRoot != "" && !filepath.IsAbs(config.Repositories.WhaleRoot) {
		return Config{}, errors.New("repositories whale_root must be absolute")
	}
	if spool := config.Repositories.LoadSpoolRoot; spool != "" && (!filepath.IsAbs(spool) || filepath.Dir(filepath.Clean(spool)) == filepath.Clean(spool) || strings.ContainsAny(spool, "\x00\r\n")) {
		return Config{}, errors.New("repositories load_spool_root must be an absolute dedicated directory")
	}
	if config.Repositories.MaxDumpSize < 0 {
		return Config{}, errors.New("repositories max_dump_size cannot be negative")
	}
	if err := validateUpload(file.Upload, file.Repositories.ResultsRoot); err != nil {
		return Config{}, err
	}
	if file.Mobile.MaxDownloadSize < 0 {
		return Config{}, errors.New("mobile.max_download_size must not be negative")
	}
	if file.Mobile.MaxReadSpoolSize < 0 {
		return Config{}, errors.New("mobile.max_read_spool_size must not be negative")
	}
	if file.Mobile.TempRoot != "" && (!filepath.IsAbs(file.Mobile.TempRoot) || filepath.Clean(file.Mobile.TempRoot) == string(filepath.Separator) || strings.ContainsAny(file.Mobile.TempRoot, "\x00\r\n")) {
		return Config{}, errors.New("mobile.temp_root must be an absolute dedicated directory")
	}
	if _, err := onboarding.CanonicalEmail(config.Repositories.RecoveryAdminContact); err != nil {
		return Config{}, errors.New("repositories recovery_admin_contact must be a plain mailbox address")
	}
	if config.MessageIDDomain == "" || strings.ContainsAny(config.MessageIDDomain, "@<>\r\n \t") {
		return Config{}, errors.New("SMTP message_id_domain is required")
	}
	smtpForValidation := config.SMTP
	if smtpForValidation.Username != "" && secrets&SecretSMTP == 0 {
		// Validate the non-secret AUTH shape without opening the password file
		// for tools which never submit mail.
		smtpForValidation.Password = "configured-out-of-process"
	}
	if err := smtpsubmit.ValidateConfig(smtpForValidation); err != nil {
		return Config{}, fmt.Errorf("SMTP config: %w", err)
	}
	if err := validatePublicShares(file.PublicShares, file.Repositories.ResultsRoot); err != nil {
		return Config{}, err
	}
	return config, nil
}

// resolveOperatorBranding reads and validates the operator's server-wide
// logo/color, falling back per-property to the filees:space default: no
// logo_file means the product mark, not "no logo"; no leading_color means
// the product accent color (realmbranding.Normalize's own default).
func resolveOperatorBranding(file OperatorBrandingFile) (realmbranding.Branding, error) {
	if file.LogoFile == "" {
		branding := onboarding.DefaultBranding()
		if file.LeadingColor != "" {
			branding.LeadingColor = file.LeadingColor
		}
		return realmbranding.Normalize(branding)
	}
	if !filepath.IsAbs(file.LogoFile) {
		return realmbranding.Branding{}, errors.New("logo_file must be absolute")
	}
	if err := requireRegularNotWritable(file.LogoFile); err != nil {
		return realmbranding.Branding{}, fmt.Errorf("logo_file: %w", err)
	}
	mediaType, err := operatorLogoMediaType(file.LogoFile)
	if err != nil {
		return realmbranding.Branding{}, err
	}
	raw, err := os.ReadFile(file.LogoFile)
	if err != nil {
		return realmbranding.Branding{}, fmt.Errorf("logo_file: %w", err)
	}
	// PrepareLogo, not FromBytes. An administrator putting a PNG in
	// /etc/filees is doing the same thing as an owner picking one in the
	// interface, and the interface has always scaled what it was given while
	// this path only measured it. The same image was accepted from a client
	// and refused from the configuration, with a message that named neither
	// the limit nor the existence of a path that would have fitted it.
	//
	// An image already small enough passes through untouched, so nothing that
	// worked before behaves differently.
	return realmbranding.PrepareLogo(file.LeadingColor, mediaType, raw)
}

func operatorLogoMediaType(path string) (string, error) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png", nil
	case ".jpg", ".jpeg":
		return "image/jpeg", nil
	default:
		return "", errors.New("logo_file must be .png, .jpg or .jpeg")
	}
}

func (p PublicSharesFile) EffectiveStateRoot(resultsRoot string) string {
	if p.StateRoot != "" {
		return filepath.Clean(p.StateRoot)
	}
	return filepath.Join(resultsRoot, "public-shares")
}

func (p PublicSharesFile) EffectiveAuthorityStagingRoot() string {
	if p.AuthorityStagingRoot != "" {
		return filepath.Clean(p.AuthorityStagingRoot)
	}
	return "/var/filees-downloads/authority"
}

func (p PublicSharesFile) EffectiveMaxLeafSize() int64 {
	if p.MaxLeafSize != 0 {
		return p.MaxLeafSize
	}
	return 1 << 30
}

func (p PublicSharesFile) EffectiveMaxChannelsPerRealm() int {
	if p.MaxChannelsPerRealm != 0 {
		return p.MaxChannelsPerRealm
	}
	return 128
}

func (u UploadFile) Enabled() bool { return u.IntakeRoot != "" }

func (u UploadFile) EffectiveTrashRoot(resultsRoot string) string {
	if u.TrashRoot != "" {
		return filepath.Clean(u.TrashRoot)
	}
	if resultsRoot == "" {
		return ""
	}
	return filepath.Join(resultsRoot, "upload-reject")
}

func validateUpload(u UploadFile, resultsRoot string) error {
	if u.MaxTrashSize < 0 {
		return errors.New("upload max_trash_size must not be negative")
	}
	if u.IntakeRoot == "" && u.TrashRoot == "" && len(u.AVCommand) == 0 && u.MaxTrashSize == 0 {
		return nil
	}
	if u.IntakeRoot == "" || !filepath.IsAbs(u.IntakeRoot) {
		return errors.New("upload intake_root must be an absolute path")
	}
	if trash := u.EffectiveTrashRoot(resultsRoot); trash == "" || !filepath.IsAbs(trash) {
		return errors.New("upload trash_root must be an absolute path")
	}
	if filepath.Clean(u.IntakeRoot) == u.EffectiveTrashRoot(resultsRoot) {
		return errors.New("upload intake_root and trash_root must differ")
	}
	if len(u.AVCommand) > 0 && !filepath.IsAbs(u.AVCommand[0]) {
		return errors.New("upload av_command must be an absolute executable")
	}
	return nil
}

func validatePublicShares(p PublicSharesFile, resultsRoot string) error {
	if !p.Enabled {
		return nil
	}
	if _, err := storage.CleanupInterval(p.CleanupInterval); err != nil {
		return fmt.Errorf("public_shares: %w", err)
	}
	base, err := url.Parse(p.BaseURL)
	if err != nil || base.Scheme != "https" || base.Host == "" || (base.Path != "" && base.Path != "/") || base.RawQuery != "" || base.Fragment != "" {
		return errors.New("public_shares base_url must be an HTTPS origin")
	}
	if !filepath.IsAbs(p.EffectiveStateRoot(resultsRoot)) || !filepath.IsAbs(p.FrostKeyFile) || !filepath.IsAbs(p.EffectiveAuthorityStagingRoot()) {
		return errors.New("public_shares state, frost key and staging paths must be absolute")
	}
	if p.EffectiveMaxLeafSize() <= 0 || p.EffectiveMaxLeafSize() > 1<<40 {
		return errors.New("public_shares max_size must be positive and at most 1 TiB")
	}
	if p.EffectiveMaxChannelsPerRealm() < 1 || p.EffectiveMaxChannelsPerRealm() > 100000 {
		return errors.New("public_shares max_channels_per_realm must be 1 to 100000")
	}
	if p.RecipientOTPSendsPerInvitation < 0 || p.RecipientOTPSendsPerInvitation > 1000 || p.RecipientOTPSendsPerChannel < 0 || p.RecipientOTPSendsPerChannel > 100000 {
		return errors.New("public_shares recipient_otp_sends_per_invitation must be 0 to 1000 and recipient_otp_sends_per_channel 0 to 100000")
	}
	if p.BackchannelNetwork != "unix" {
		return errors.New("public_shares backchannel requires unix; migrate TCP to OpenSSH Unix socket forwarding")
	}
	if !filepath.IsAbs(p.BackchannelAddress) {
		return errors.New("public_shares unix backchannel address must be absolute")
	}
	return nil
}

func readPrivateSecret(path string) ([]byte, error) {
	if err := requirePrivate(path); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	raw = bytes.TrimSuffix(raw, []byte("\n"))
	raw = bytes.TrimSuffix(raw, []byte("\r"))
	if len(raw) == 0 || len(raw) > 4096 || bytes.IndexByte(raw, 0) >= 0 {
		return nil, errors.New("secret file is empty, oversized or contains NUL")
	}
	return raw, nil
}

func requirePrivate(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("secret file %s must be regular and mode 0600", path)
	}
	return nil
}

func requireRegularNotWritable(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("config file %s must not be writable by group or others", path)
	}
	return nil
}

func optionalDuration(value string, fallback time.Duration) (time.Duration, error) {
	if strings.TrimSpace(value) == "" {
		return fallback, nil
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration <= 0 {
		return 0, errors.New("must be a positive duration")
	}
	return duration, nil
}
