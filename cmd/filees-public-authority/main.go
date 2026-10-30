package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"filees/internal/obsandbox"
	"filees/internal/storagewatch"
	"filees/pkg/repoworker"
	"filees/pkg/serverconfig"
	"filees/public-shares/authority"
	"filees/public-shares/backchannel"
	"filees/public-shares/channel"
	"filees/public-shares/recipientotp"
	"filees/public-shares/storage"
)

const authoritySandboxPromises = "stdio rpath wpath cpath fattr flock proc exec prot_exec unix inet"
const publicMailerPath = "/usr/local/libexec/filees/filees-mail"

func main() {
	configPath := flag.String("config", "/etc/filees/server.json", "FileES server configuration")
	check := flag.Bool("check-maintenance", false, "check private staging maintenance status without starting the service")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	if *check {
		err = checkMaintenance(*configPath)
	} else {
		err = run(ctx, *configPath)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "filees-public-authority:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, configPath string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	config, err := serverconfig.LoadFor(configPath, serverconfig.SecretPublicShares)
	if err != nil {
		return err
	}
	if !config.PublicShares.Enabled {
		return errors.New("public shares are disabled")
	}
	r := config.Repositories
	stateRoot := config.PublicShares.EffectiveStateRoot(r.ResultsRoot)
	stagingRoot := config.PublicShares.EffectiveAuthorityStagingRoot()
	if err := os.MkdirAll(stateRoot, 0700); err != nil {
		return err
	}
	if err := os.MkdirAll(stagingRoot, 0700); err != nil {
		return err
	}
	owner, err := storage.Own(stagingRoot)
	if err != nil {
		return err
	}
	defer owner.Close()
	var active storage.Activity
	defer active.StopAndWait()
	listener, cleanup, err := listen(config.PublicShares)
	if err != nil {
		return err
	}
	defer cleanup()
	mailer, mailerDone, err := startPublicMailer(configPath, owner)
	if err != nil {
		return err
	}
	mailerWaited := false
	defer func() {
		if !mailerWaited {
			_ = mailer.Process.Kill()
			<-mailerDone
		}
	}()
	svnlook := r.EffectiveSVNLookBinary()
	if !filepath.IsAbs(svnlook) {
		return errors.New("svnlook path must be absolute")
	}
	writeGate := storagewatch.Gate{Root: config.Activation.Root}
	prepareCtx, prepareDone := context.WithTimeout(ctx, 15*time.Second)
	err = writeGate.Prepare(prepareCtx)
	prepareDone()
	if err != nil {
		return err
	}
	paths := append(authorityGateSandboxPaths(config.Activation.Root), []obsandbox.Path{
		{Label: "public-share-state", Name: stateRoot, Perms: "rwc"},
		{Label: "service-working-copy", Name: config.Activation.ServiceWorkingCopy, Perms: "r"},
		{Label: "repositories", Name: r.Root, Perms: "r"},
		{Label: "authority-staging", Name: stagingRoot, Perms: "rwc"},
		{Label: "svnlook", Name: svnlook, Perms: "rx"},
		{Label: "null-device", Name: "/dev/null", Perms: "rw"},
		{Label: "loader", Name: "/usr/libexec/ld.so", Perms: "rx"},
		{Label: "loader-hints", Name: "/var/run/ld.so.hints", Perms: "r"},
		{Label: "system-libraries", Name: "/usr/lib", Perms: "r"},
		{Label: "local-libraries", Name: "/usr/local/lib", Perms: "r"},
	}...)
	if config.PublicShares.BackchannelNetwork == "unix" {
		paths = append(paths, obsandbox.Path{Label: "backchannel-socket", Name: config.PublicShares.BackchannelAddress, Perms: "rwc"})
	}
	if err := obsandbox.Apply(obsandbox.Profile{Name: "filees-public-authority", Promises: authoritySandboxPromises, Paths: paths}); err != nil {
		return err
	}
	publisher := repoworker.ServicePublisher{ServiceWC: config.Activation.ServiceWorkingCopy}
	channels := &channel.Store{Root: stateRoot, Authority: publisher}
	otp := &recipientotp.Service{
		Root: filepath.Join(stateRoot, "recipient-otp"), Key: config.PublicShareFrostKey, Channels: channels,
		Outbox:             repoworker.PublicShareOutbox{Root: filepath.Join(stateRoot, "outbox")},
		SendsPerInvitation: config.PublicShares.RecipientOTPSendsPerInvitation,
		SendsPerChannel:    config.PublicShares.RecipientOTPSendsPerChannel,
	}
	staging := &storage.Staging{Root: stagingRoot}
	interval, _ := storage.CleanupInterval(config.PublicShares.CleanupInterval)
	maintenance := &storage.Maintenance{Root: stagingRoot, Interval: interval, Sweep: func(ctx context.Context, now time.Time) (storage.SweepResult, error) {
		result, err := staging.Sweep(ctx, now)
		otpResult, otpErr := otp.Sweep(ctx, now)
		result.Add(otpResult)
		return result, errors.Join(err, otpErr)
	}, Report: func(err error) { fmt.Fprintln(os.Stderr, "filees-public-authority maintenance:", err) }}
	stopMaintenance := maintenance.Start(ctx)
	defer stopMaintenance()
	resolver := authority.Resolver{Channels: channels, Source: authority.SVNLookSource{SVNLook: svnlook, RepositoriesRoot: r.Root}, Trees: authority.NewTreeCache(256), FrostKey: config.PublicShareFrostKey, StagingRoot: stagingRoot, Staging: staging, MaxLeafSize: config.PublicShares.EffectiveMaxLeafSize(), RecipientOTP: otp}
	resolver.WritesHeld = writeGate.Held
	resolver.WithWrites = writeGate.WithWriter
	handler := backchannel.Server{Authority: resolver, FetchSlots: make(chan struct{}, 2)}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !active.Enter() {
			http.Error(w, "service stopping", http.StatusServiceUnavailable)
			return
		}
		defer active.Leave()
		handler.ServeHTTP(w, r)
	}), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 0, IdleTimeout: 30 * time.Second}
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(listener) }()
	select {
	case <-ctx.Done():
		_ = server.Close()
		_ = mailer.Process.Kill()
		<-mailerDone
		mailerWaited = true
		return nil
	case err := <-serveDone:
		cancel()
		_ = mailer.Process.Kill()
		<-mailerDone
		mailerWaited = true
		return err
	case err := <-mailerDone:
		cancel()
		mailerWaited = true
		_ = server.Close()
		if err == nil {
			err = errors.New("public share mailer stopped")
		}
		return fmt.Errorf("public share mailer: %w", err)
	}
}

func checkMaintenance(configPath string) error {
	config, err := serverconfig.LoadFor(configPath, serverconfig.SecretPublicShares)
	if err != nil {
		return err
	}
	if !config.PublicShares.Enabled {
		return errors.New("public shares are disabled")
	}
	interval, err := storage.CleanupInterval(config.PublicShares.CleanupInterval)
	if err != nil {
		return err
	}
	if err := obsandbox.Apply(obsandbox.Profile{Name: "filees-authority-maintenance-check", Promises: "stdio rpath", Paths: []obsandbox.Path{{Label: "maintenance-status", Name: config.PublicShares.EffectiveAuthorityStagingRoot(), Perms: "r"}}}); err != nil {
		return err
	}
	status, err := storage.CheckMaintenance(config.PublicShares.EffectiveAuthorityStagingRoot(), interval, time.Now())
	if encodeErr := json.NewEncoder(os.Stdout).Encode(status); encodeErr != nil {
		return encodeErr
	}
	return err
}

// A spool is a guarded writer: completion must also persist cache invalidation.
// Unveil only its private epoch directory, never the whole activation root.
func authorityGateSandboxPaths(root string) []obsandbox.Path {
	return []obsandbox.Path{
		{Label: "capacity-policy", Name: filepath.Join(root, "capacity-write-policy.json"), Perms: "r"},
		{Label: "capacity-writer-lock", Name: filepath.Join(root, ".capacity-writers.lock"), Perms: "rw"},
		{Label: "capacity-writer-acknowledgements", Name: filepath.Join(root, "capacity-active-writers"), Perms: "rwc"},
		{Label: "state-observation", Name: filepath.Join(root, "state-observation"), Perms: "rwc"},
	}
}

func startPublicMailer(configPath string, owner *storage.Owner) (*exec.Cmd, <-chan error, error) {
	command := exec.Command(publicMailerPath, "-config", configPath, "public-loop")
	command.Stdout, command.Stderr = os.Stdout, os.Stderr
	// SIGKILL cannot run the parent's kill/wait defer. Keep the lifetime lock
	// in the mailer too, so neither a replacement authority nor an installer
	// can mistake that orphan for a completely stopped service family.
	if err := owner.Inherit(command); err != nil {
		return nil, nil, fmt.Errorf("inherit public share lifetime: %w", err)
	}
	if err := command.Start(); err != nil {
		return nil, nil, fmt.Errorf("start public share mailer: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	return command, done, nil
}

func listen(config serverconfig.PublicSharesFile) (net.Listener, func(), error) {
	if config.BackchannelNetwork != "unix" {
		return nil, nil, errors.New("backchannel requires unix; migrate TCP to OpenSSH Unix socket forwarding")
	}
	return backchannel.ListenUnix(config.BackchannelAddress, config.BackchannelSocketGroup)
}
