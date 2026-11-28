package servertool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"filees/internal/storagewatch"
	control "filees/pkg/control/v1"
	"fmt"

	"filees/pkg/activation"
	"filees/pkg/onboarding"
	"filees/pkg/repoworker"
	"filees/pkg/serverconfig"
	"filees/public-shares/channel"
	"github.com/google/uuid"
	"io"
	"path/filepath"
	"time"
)

// Set only in builds that can actually serve the Gallery reader.
var previewGalleryRecovery func(context.Context, serverconfig.Config) error
var previewGalleryTicket func(context.Context, serverconfig.Config, repoworker.Dispatcher, string, control.Ticket, io.Writer) error

func RunRepositoryWorker(args []string, in io.Reader, out, stderr io.Writer) int {
	return runRepositoryWorker("/etc/filees/server.json", args, in, out, stderr)
}
func runRepositoryWorker(configPath string, args []string, in io.Reader, out, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "filees-worker repository-control: client ID required")
		return ExitUsage
	}
	config, err := serverconfig.LoadFor(configPath, serverconfig.SecretActivation|serverconfig.SecretOTP)
	if err != nil {
		report(stderr, "repository worker config", err)
		return ExitConfig
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	code := ExitTempFail
	err = (storagewatch.Gate{Root: config.Activation.Root}).WithWriter(ctx, func() error {
		if err := archiveTransitionAdmission(config.Activation.Root); err != nil {
			return err
		}
		code = runPreparedRepositoryWorker(config, args, in, out, stderr)
		return nil
	})
	if errors.Is(err, storagewatch.ErrWriteHeld) {
		return serveCapacityRefusal(config, args[0], in, out, stderr)
	}
	if err != nil {
		report(stderr, "repository capacity admission", err)
		return ExitTempFail
	}
	return code
}

// A transient dependency refusal must not become a terminal operation record.
// This route reads only the existing authenticated view; no worker, WC
// reconciliation, ledger binding, maintenance or operation side effects run.
func serveCapacityRefusal(config serverconfig.Config, clientID string, in io.Reader, out, stderr io.Writer) int {
	raw, err := io.ReadAll(io.LimitReader(in, control.MaxShareTicketBytes+1))
	if err != nil || len(raw) > control.MaxShareTicketBytes {
		return ExitData
	}
	ticket, err := control.ParseTicket(bytes.TrimSpace(raw))
	if err != nil || len(raw) > control.TicketByteLimit(ticket.Type) || ticket.ClientID != clientID {
		return ExitData
	}
	if _, err := (repoworker.ViewResolver{ServiceWC: config.Activation.ServiceWorkingCopy}).Resolve(clientID); err != nil {
		return ExitUnavailable
	}
	result, err := control.NewErrorResult(ticket.OperationID, ticket.RequestID, ticket.Type, control.ErrorBody{Code: "STORAGE_INSUFFICIENT", Message: "Server writes are temporarily held until storage recovery"}, time.Now())
	if err == nil {
		err = json.NewEncoder(out).Encode(result)
	}
	if err != nil {
		report(stderr, "repository capacity refusal", err)
		return ExitData
	}
	return ExitOK
}

func runPreparedRepositoryWorker(config serverconfig.Config, args []string, in io.Reader, out, stderr io.Writer) int {
	r := config.Repositories
	if !filepath.IsAbs(r.Root) || !filepath.IsAbs(r.ResultsRoot) || !filepath.IsAbs(r.DataAuthzFile) || !filepath.IsAbs(r.SVNAdminBinary) || r.URLPrefix == "" {
		fmt.Fprintln(stderr, "repository worker: repository configuration is incomplete")
		return ExitConfig
	}
	if err := repoworker.ValidateURLPrefix(r.URLPrefix); err != nil {
		report(stderr, "repository worker url_prefix", err)
		return ExitConfig
	}
	// Outside the WC and worker locks, inside capacity admission. A held
	// Gallery realm must not deny unrelated repository operations.
	if previewGalleryRecovery != nil {
		if err := previewGalleryRecovery(context.Background(), config); err != nil {
			report(stderr, "gallery publication recovery", err)
		}
	}
	archiveRoot := r.DeletionArchiveRoot
	if archiveRoot == "" {
		archiveRoot = filepath.Join(r.ResultsRoot, "deleted-repositories")
	}
	runner := repoworker.SVNPublishRunner{SVN: config.Activation.SVNBinary, WorkingCopy: config.Activation.ServiceWorkingCopy}
	pathOwners := repoworker.SVNPathOwners{SVN: config.Activation.SVNBinary, RepositoriesRoot: r.Root, ServiceWC: config.Activation.ServiceWorkingCopy}
	activationManager, err := activation.NewUnderServiceWorkingCopyLock(config.Activation, nil)
	if err != nil {
		report(stderr, "repository worker activation", err)
		return ExitConfig
	}
	publisher := repoworker.ServicePublisher{ServiceWC: config.Activation.ServiceWorkingCopy, DataAuthzFile: r.DataAuthzFile, PublicShareStateRoot: config.PublicShares.EffectiveStateRoot(r.ResultsRoot), Runner: runner, RepositoryHead: pathOwners.Head}
	publisher.WithRealmSessionsStopped = activationManager.WithRealmSessionsStopped
	publisher.EnsureLockGuards = func(repoID string) error {
		if _, err := uuid.Parse(repoID); err != nil {
			return err
		}
		return repoworker.InstallLockGuards(filepath.Join(r.Root, repoID), repositoryWorkerPath)
	}
	effects := repoworker.ServerEffects{SVNAdmin: r.SVNAdminBinary, RepositoriesRoot: r.Root, DataAuthzFile: r.DataAuthzFile, DeletionArchiveRoot: archiveRoot, DeletionRetentionDays: r.EffectiveDeletionRetentionDays(), Authority: publisher, RealmQuotaBytes: config.Demo.RealmQuota}
	effects.LockGuardExecutable = repositoryWorkerPath
	backend := &repoworker.DurableBackend{Root: filepath.Join(r.ResultsRoot, "backend"), URLPrefix: r.URLPrefix, Effects: effects}
	store, err := repoworker.NewFileStore(filepath.Join(r.ResultsRoot, "results"))
	if err != nil {
		report(stderr, "repository worker store", err)
		return ExitConfig
	}
	capacity := repoworker.FilesystemCapacity{Root: r.Root}
	reservations := &repoworker.FileReservationLedger{Root: filepath.Join(r.ResultsRoot, "reservations"), Capacity: capacity}
	lockReleases := &repoworker.FileLockReleaseStore{Root: filepath.Join(r.ResultsRoot, "lock-release-requests")}
	lockAuthority := repoworker.SVNAdminLockAuthority{SVNAdmin: r.SVNAdminBinary, RepositoriesRoot: r.Root}
	onboardingFiles, err := onboarding.OpenPrepared(config.Root, config.Onboarding, onboarding.Access{Areas: onboarding.AreaOperations | onboarding.AreaAudit, NeedOTP: true})
	if err != nil {
		report(stderr, "repository worker onboarding", err)
		return ExitConfig
	}
	aliases := repoworker.RealmAliases{ServiceWC: config.Activation.ServiceWorkingCopy, Runner: runner}
	realmRemovalStore := repoworker.RealmRemovalStore{Root: filepath.Join(r.ResultsRoot, "realm-removals"), OTPPepper: config.Onboarding.OTPPepper, TTL: config.Onboarding.OperationTTL, Attempts: config.Onboarding.OTPAttempts}
	recoveryPublisher := realmRecoveryPublisher{
		ArchiveRoot: archiveRoot,
		Manifests:   repoworker.RecoveryManifestStore{Root: filepath.Join(r.ResultsRoot, "recovery-manifests")},
		Keys:        repoworker.RecoveryKeyStore{Root: filepath.Join(r.ResultsRoot, "recovery-keys")},
	}
	repositoryRecovery := repositoryRecoveryPublisher{
		Backend: backend, ArchiveRoot: archiveRoot,
		Manifests: recoveryPublisher.Manifests, Keys: recoveryPublisher.Keys,
	}
	erasureStore := repoworker.DataErasureStore{Root: filepath.Join(r.ResultsRoot, "data-erasure")}
	var publicShares repoworker.PublicShareService
	var publicShareChannels *channel.Store
	if config.PublicShares.Enabled {
		stateRoot := config.PublicShares.EffectiveStateRoot(r.ResultsRoot)
		publicShareChannels = &channel.Store{Root: stateRoot, Authority: publisher, TokenKey: config.Onboarding.OTPPepper, MaxChannelsPerRealm: config.PublicShares.EffectiveMaxChannelsPerRealm(), PasswordRequired: config.PublicShares.PasswordRequired}
		publicShares = repoworker.ChannelPublicShareService{BaseURL: config.PublicShares.BaseURL, Channels: publicShareChannels, Deliverer: repoworker.PublicShareOutbox{Root: filepath.Join(stateRoot, "outbox")}}
	}
	realmRemoval := realmRemovalCoordinator{
		Store:         realmRemovalStore,
		SnapshotScope: publisher.SnapshotRealmScope,
		ActiveClients: activationManager.ActiveClientsInRealm,
		Execute: realmRemovalExecutor{
			GUIBlobs: repoworker.GUIBlobStore{Root: filepath.Join(r.ResultsRoot, "gui-blobs")},
			Store:    realmRemovalStore, Backend: backend, Recovery: recoveryPublisher,
			Publisher: publisher, Activation: activationManager, Erasure: erasureStore, PublicShares: publicShareChannels,
			ErasureMaxDays: r.EffectiveDataErasureMaxDays(),
		}.Execute,
		Manifests: recoveryPublisher.Manifests,
	}
	// A dedicated subdirectory of ResultsRoot (not the deletion-archive root):
	// ReapDeletionArchives above hard-fails the whole worker startup on any
	// *.json file in DeletionArchiveRoot it doesn't recognize, and
	// svnrotate.LoadGeneration's own archive metadata is a different shape.
	// Living under ResultsRoot keeps it covered by the existing unveil grant
	// without a new one.
	dumpLoader := repoworker.DumpLoadService{
		ServiceWC:        config.Activation.ServiceWorkingCopy,
		RepositoriesRoot: r.Root,
		ArchiveDir:       filepath.Join(r.ResultsRoot, "load-dump-archive"),
		DataAuthzFile:    r.DataAuthzFile,
		SVNAdmin:         r.SVNAdminBinary,
		SVNLook:          r.EffectiveSVNLookBinary(),
		SVNDumpFilter:    r.EffectiveSVNDumpFilterBinary(),
		SpoolRoot:        r.EffectiveLoadSpoolRoot(),
		MaxDumpBytes:     r.MaxDumpSize,
	}
	var uploadChannels repoworker.UploadChannelService
	if publicShareChannels != nil {
		uploadChannels = repoworker.ChannelUploadService{Channels: publicShareChannels, Backend: backend, Deliverer: repoworker.UploadChannelOutbox{Root: filepath.Join(config.PublicShares.EffectiveStateRoot(r.ResultsRoot), "upload-outbox")}, TrashRoot: config.Upload.EffectiveTrashRoot(r.ResultsRoot)}
	}
	worker := &repoworker.Worker{GUIBlobs: &repoworker.GUIBlobStore{Root: filepath.Join(r.ResultsRoot, "gui-blobs")}, Backend: backend, GenericDelete: publisher, Activator: effects, Capacity: capacity, Reservations: reservations, Store: store, MobilePairing: mobilePairingMinter{onboardingFiles}, Aliases: aliases, Grants: publisher, Branding: publisher, EditingPolicies: publisher, PublicShares: publicShares, UploadChannels: uploadChannels, LockReleases: lockReleases, LockAuthority: lockAuthority, LockProjector: publisher, ClientDetacher: clientDetacher{manager: activationManager}, RealmRemoval: realmRemoval, RepositoryRecovery: repositoryRecovery, RecoveryAdminContact: r.RecoveryAdminContact, DataErasureMaxDays: r.EffectiveDataErasureMaxDays(), DumpLoader: dumpLoader, Demo: config.Demo.Enabled}
	worker.PassportPreparations = &repoworker.PassportPreparations{
		Root: filepath.Join(r.ResultsRoot, "passport-preparations"),
		Authority: repoworker.PassportReplacementAuthority{
			Locks: lockAuthority, ServiceWC: config.Activation.ServiceWorkingCopy,
			PathOwners: repoworker.SVNPathOwners{SVN: config.Activation.SVNBinary, RepositoriesRoot: r.Root, ServiceWC: config.Activation.ServiceWorkingCopy},
		},
	}
	worker.PassportExecutions = &repoworker.PassportExecutions{
		Authority: worker.PassportPreparations.Authority, GuardExecutable: repositoryWorkerPath,
	}
	dispatcher := repoworker.Dispatcher{
		Worker: worker, Resolver: repoworker.ViewResolver{ServiceWC: config.Activation.ServiceWorkingCopy},
		Admission: admissionChain{
			realmRemovalAdmission{Fences: activationManager},
			demoRealmAdmission{Policy: config.Demo, Activations: activationManager},
		},
	}
	// Gallery owns its own service lock, releasing it before publication.
	// Do not wait for an untrusted input stream under either shared lock.
	var galleryTicket *control.Ticket
	if previewGalleryTicket != nil && config.Gallery != nil && config.Gallery.Enabled {
		raw, err := io.ReadAll(io.LimitReader(in, repoworker.MaxTicketBytes+1))
		if err != nil || len(raw) > repoworker.MaxTicketBytes {
			return ExitData
		}
		var route struct {
			Type control.TicketType `json:"type"`
		}
		if err = json.Unmarshal(raw, &route); err != nil {
			return ExitData
		}
		if route.Type == control.TicketSetGalleryDeclaration {
			t, e := control.ParseTicket(raw)
			if e != nil || len(raw) > control.TicketByteLimit(route.Type) || t.ClientID != args[0] {
				return ExitData
			}
			galleryTicket = &t
		} else {
			in = bytes.NewReader(raw)
		}
	}
	if err := repoworker.WithFileLock(filepath.Join(r.ResultsRoot, ".worker.lock"), func() error {
		if galleryTicket != nil {
			return previewGalleryTicket(context.Background(), config, dispatcher, args[0], *galleryTicket, out)
		}
		return withServiceWorkingCopy(context.Background(), config.Activation, func() error {
			ctx := context.Background()
			if err := backend.ReapFailedCreates(ctx); err != nil {
				return err
			}
			if err := backend.RepairLegacyUploadTrashPurposes(ctx); err != nil {
				return err
			}
			// Upgrade existing shelf relations under the same authority/WC locks.
			if config.PublicShares.Enabled {
				if err := backend.RefreshUploadProjection(ctx); err != nil {
					return err
				}
			}
			if err := backend.ReapUncommittedDeletes(ctx); err != nil {
				return err
			}
			if _, err := repoworker.ReapDeletionArchives(archiveRoot, time.Now()); err != nil {
				return err
			}
			if _, err := reapRecoveryCapabilities(r.ResultsRoot, time.Now()); err != nil {
				return err
			}
			// Maintenance errors preserve records and must not deny unrelated requests.
			if _, err := sweepLockReleases(ctx, config); err != nil {
				report(stderr, "lock request maintenance", err)
			}
			return dispatcher.Serve(ctx, args[0], in, out)
		})
	}); err != nil {
		report(stderr, "repository worker", err)
		return ExitData
	}
	return ExitOK
}

type clientDetacher struct{ manager *activation.Manager }

func (d clientDetacher) DetachClient(ctx context.Context, clientID string) (int64, error) {
	if d.manager == nil {
		return 0, fmt.Errorf("activation manager is unavailable")
	}
	return d.manager.Revoke(ctx, clientID, "client requested server detach")
}

// mobilePairingMinter adapts onboarding.Files.CreateMobilePairing to
// repoworker.MobilePairingMinter.
type mobilePairingMinter struct{ files *onboarding.Files }

func (m mobilePairingMinter) CreatePairing(realmID string, repos []repoworker.MobilePairingRepoGrant) (string, time.Time, error) {
	grants := make([]onboarding.MobileRepositoryGrant, 0, len(repos))
	for _, r := range repos {
		grants = append(grants, onboarding.MobileRepositoryGrant{RepoID: r.RepoID, Access: r.Access, AttachmentPolicy: r.AttachmentPolicy})
	}
	token, receipt, err := m.files.CreateMobilePairing(realmID, grants)
	return token, receipt.ExpiresAt, err
}
