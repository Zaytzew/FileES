package servertool

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"filees/internal/mobileworker"
	"filees/pkg/repoworker"
	"filees/pkg/serverconfig"
	"github.com/google/uuid"
)

const (
	demoPhoneRepositoryName = "FileES Demo"
	demoPhoneSampleName     = "FileES-demo.txt"
	demoPhoneSampleText     = "To jest przykładowy udział demo FileES. Zniknie razem z demo, więc nie zostawiaj tu niczego ważnego.\n\n" +
		"This is a sample FileES demo share. It disappears when the demo ends, so do not keep anything important here.\n"
)

// demoPhoneSeedOperationID derives the one creation operation of a phone realm's
// sample repository, so a phone repeating the finish resumes it instead of
// creating a second one.
func demoPhoneSeedOperationID(realmID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("filees-demo-phone-seed:"+realmID)).String()
}

// seedDemoPhoneRepository gives a new phone realm the share it shows
// (implementation notes (not distributed)): a phone cannot create one and
// nobody else is there to do it. The repository goes through the same durable
// backend as a desktop's CREATE_REPOSITORY, under the realm's phone quota, and
// the reaper removes it with the realm like any other owned repository.
func seedDemoPhoneRepository(ctx context.Context, config serverconfig.Config, guardExecutable, realmID string) error {
	r := config.Repositories
	if !filepath.IsAbs(r.Root) || !filepath.IsAbs(r.ResultsRoot) || !filepath.IsAbs(r.DataAuthzFile) || !filepath.IsAbs(r.SVNAdminBinary) || r.URLPrefix == "" {
		return errors.New("repository configuration is incomplete")
	}
	if err := repoworker.ValidateURLPrefix(r.URLPrefix); err != nil {
		return err
	}
	restoreTemp, err := prepareMobileTemp(config.Mobile.TempRoot)
	if err != nil {
		return err
	}
	defer restoreTemp()
	runner := repoworker.SVNPublishRunner{SVN: config.Activation.SVNBinary, WorkingCopy: config.Activation.ServiceWorkingCopy}
	publisher := repoworker.ServicePublisher{ServiceWC: config.Activation.ServiceWorkingCopy, DataAuthzFile: r.DataAuthzFile, Runner: runner}
	effects := repoworker.ServerEffects{
		SVNAdmin: r.SVNAdminBinary, RepositoriesRoot: r.Root, DataAuthzFile: r.DataAuthzFile,
		LockGuardExecutable: guardExecutable, RealmQuotaBytes: config.Demo.PhoneRealmQuota, Authority: publisher,
	}
	backend := &repoworker.DurableBackend{Root: filepath.Join(r.ResultsRoot, "backend"), URLPrefix: r.URLPrefix, Effects: effects}
	operationID := demoPhoneSeedOperationID(realmID)
	return repoworker.WithFileLock(filepath.Join(r.ResultsRoot, ".worker.lock"), func() error {
		return withServiceWorkingCopy(ctx, config.Activation, func() error {
			repository, err := backend.Create(ctx, operationID, realmID, demoPhoneRepositoryName)
			if err != nil {
				return err
			}
			if err := commitDemoPhoneSample(ctx, config, filepath.Join(r.Root, repository.RepoID), operationID); err != nil {
				return err
			}
			return effects.Activate(ctx, repository.RepoID, realmID)
		})
	})
}

// commitDemoPhoneSample leaves one file for the phone to browse and open. Only
// an empty repository gets it, so a repeated finish does not touch what the
// phone has uploaded since.
func commitDemoPhoneSample(ctx context.Context, config serverconfig.Config, repositoryPath, requestID string) error {
	svnlook := config.Repositories.EffectiveSVNLookBinary()
	youngest, err := mobileworker.SVNReader{SvnPath: config.Activation.SVNBinary, SvnlookPath: svnlook}.Youngest(ctx, repositoryPath)
	if err != nil {
		return err
	}
	if youngest > 0 {
		return nil
	}
	spool, err := os.CreateTemp("", "filees-demo-phone-sample-")
	if err != nil {
		return err
	}
	defer os.Remove(spool.Name())
	if _, err := spool.WriteString(demoPhoneSampleText); err != nil {
		spool.Close()
		return err
	}
	if err := spool.Close(); err != nil {
		return err
	}
	_, err = mobileworker.SVNAppender{SvnPath: config.Activation.SVNBinary, SvnlookPath: svnlook}.AppendFile(ctx, repositoryPath, "", demoPhoneSampleName, spool.Name(), requestID, false)
	return err
}
