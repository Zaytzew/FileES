//go:build windows && !nocfapi

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"filees/pkg/localrepo"
	"github.com/google/uuid"
)

// Always authenticate the ORIGINAL serialized plan before deriving an execution
// view. Neither ordering nor the historical wrong SourceID is written back.
func (f *nativeConversionEffects) validatePreparedPlan(ctx context.Context, r localrepo.ConversionRecord, inspectRoot bool) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !r.Prepared {
		return false, nil
	}
	if r.PlanPath != f.receipt("plan") {
		return false, errors.New("conversion plan escaped its private operation directory")
	}
	var plan conversionFSPlan
	if err := conversionReadJSON(r.PlanPath, &plan); err != nil {
		return false, err
	}
	digest, err := conversionDigest(plan)
	if err != nil {
		return false, err
	}
	if digest != r.PlanSHA256 || plan.Schema != "filees.conversion-fs/v1" || plan.Operation != r.ID || plan.Attachment != r.AttachmentID || plan.URL != r.RepoURL || plan.SourceID != r.SourceFileID || plan.Revision != r.Revision || uuid.Validate(plan.UUID) != nil || len(plan.Objects) == 0 || len(plan.Objects) > 100000 {
		return false, errors.New("conversion immutable plan differs from its journal")
	}
	locals, root := int64(0), -1
	seen := map[string]bool{}
	for i, node := range plan.Objects {
		if _, err := conversionDecodeStreams(node.Streams); err != nil {
			return false, err
		}
		if node.Path != "." && (!anchorBatchSafePath(node.Path) && !strings.HasPrefix(node.Path, ".svn/") && !strings.HasPrefix(node.Path, ".filees/") && node.Path != ".svn" && node.Path != ".filees") {
			return false, errors.New("unsafe conversion plan path")
		}
		if filepath.ToSlash(filepath.Clean(node.Path)) != node.Path || strings.HasPrefix(node.Path, "../") || filepath.IsAbs(node.Path) || seen[strings.ToLower(node.Path)] || node.ID == "" {
			return false, errors.New("ambiguous conversion plan object")
		}
		seen[strings.ToLower(node.Path)] = true
		if node.Local {
			locals++
		}
		if node.Path == "." {
			root = i
		}
	}
	if root < 0 || locals != r.LocalObjects || !plan.Objects[root].Directory || plan.Objects[root].Local {
		return false, errors.New("conversion plan is incomplete")
	}
	legacy := root != 0
	if !legacy {
		if plan.Objects[0].ID != r.SourceFileID || r.RootFileID != "" {
			return false, errors.New("conversion root differs from its journal")
		}
	} else {
		// Exactly the old lexical-order defect, not arbitrary reordering or a
		// different identity. All original nodes and checksums stay authoritative.
		if plan.Objects[0].Path >= "." || plan.Objects[0].ID != r.SourceFileID || plan.Objects[root].ID == r.SourceFileID ||
			!sort.SliceIsSorted(plan.Objects, func(i, j int) bool { return plan.Objects[i].Path < plan.Objects[j].Path }) ||
			(r.RootFileID != plan.Objects[root].ID && !(inspectRoot && r.RootFileID == "" && r.Phase == localrepo.ConversionRetaining)) {
			return false, errors.New("conversion legacy root lacks its verified identity receipt")
		}
		// Root first only in this authenticated, ephemeral execution view.
		obj := plan.Objects[root]
		copy(plan.Objects[1:root+1], plan.Objects[:root])
		plan.Objects[0] = obj
	}
	f.plan = plan
	return legacy, nil
}

// No implicit Retry and no repair after the first effect. Full pinOld hashes
// every current object and checks identities/permissions/streams against the
// untouched original plan. Its handles remain held across the journal ACK.
func (f *nativeConversionEffects) PreparedRootIdentity(ctx context.Context, r localrepo.ConversionRecord) (string, error) {
	legacy, err := f.validatePreparedPlan(ctx, r, true)
	if err != nil || !legacy {
		return "", err
	}
	if r.Phase != localrepo.ConversionRetaining || r.RootFileID != "" || r.Blocked != "" || f.state != (conversionPointReceipt{}) {
		return "", errors.New("conversion root correction requires an untouched retaining stage")
	}
	if err = f.check(ctx); err != nil {
		return "", err
	}
	if _, err = os.Lstat(r.BackupPath); !conversionMissing(err) {
		return "", errors.New("conversion root correction refuses an occupied recovery path")
	}
	entries, err := os.ReadDir(f.directory)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if entry.Name() != "plan.json" {
			return "", errors.New("conversion root correction found earlier effect evidence")
		}
	}
	if err = f.pinOld(ctx, r, r.SourcePath, false); err != nil {
		return "", err
	}
	if err = validateWorkingCopyIdentity(r.SourcePath, expectedWorkingCopyIdentity(r.ServerID, r.RepoID, r.RepoURL)); err != nil {
		return "", err
	}
	info, err := f.svn.InspectConversionRoot(ctx, r.SourcePath)
	if err != nil {
		return "", err
	}
	if info.URL != r.RepoURL || info.UUID != f.plan.UUID || info.Revision != r.Revision {
		return "", errors.New("conversion root correction found another working copy")
	}
	if err = f.cut("root-identity-verified"); err != nil {
		return "", err
	}
	return f.plan.Objects[0].ID, ctx.Err()
}
