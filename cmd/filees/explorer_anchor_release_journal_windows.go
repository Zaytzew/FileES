//go:build windows && !nocfapi

package main

// Private release evidence only. No startup hook, exclusion, restoration or
// backup retirement is wired here. The private coordinator must hold wcOpMu and
// inspect actual effects before acting after an uncertain receipt. A phase is
// a persisted REQUEST, never evidence that its external effect happened.
import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unsafe"

	"filees/pkg/cloudfiles"
	"github.com/google/uuid"
	"golang.org/x/sys/windows"
)

type anchorReleaseIdentity struct {
	ServerID string
	RepoID   string
	RepoURL  string
	RepoUUID string
	WC       string
	Rel      string
	Revision int64
}

type anchorReleaseFileID struct {
	Volume uint32
	Index  uint64
}

type anchorReleaseRecord struct {
	Version  int
	ID       string
	Identity anchorReleaseIdentity
	Root     anchorReleaseFileID
	Source   anchorReleaseFileID
	USN      string
	Size     int64
	SHA256   string
	Phase    string
	Ordinary bool `json:",omitempty"`
}

type anchorReleaseJournal struct {
	store    string
	identity anchorReleaseIdentity
	id       string
}

var anchorReleasePhases = [...]string{"retained", "prepare_requested", "exclude_requested", "restore_requested"}

// Only returned before any journal/fence or mutating provider/native request.
var errAnchorReleaseMetadataBusy = errors.New("release metadata is settling before any effect")

// USN alone can change as a consequence of opening/reading the retained source.
// Accept a new token only for the same fully-local clean identity/size, while
// the source handle denies writes/deletes. Byte equality is checked separately.
func anchorRetainedMetadataCompatible(a, b cfapiAnswer, size int64) bool {
	before, e1 := strconv.ParseInt(a.USN, 10, 64)
	after, e2 := strconv.ParseInt(b.USN, 10, 64)
	return e1 == nil && e2 == nil && before > 0 && after >= before &&
		a.OK && b.OK && a.Placeholder && b.Placeholder && a.Local && b.Local &&
		!a.Partial && !b.Partial && a.InSync && b.InSync && a.Identity == b.Identity &&
		a.Size != nil && b.Size != nil && *a.Size == size && *b.Size == size
}

func sameAnchorReleaseState(a, b cfapiAnswer) bool {
	return a.OK == b.OK && a.Placeholder == b.Placeholder && a.Local == b.Local &&
		a.Partial == b.Partial && a.InSync == b.InSync && a.USN == b.USN
}

func validateAnchorReleaseIdentity(in anchorReleaseIdentity) error {
	rel, ok := cleanAnchorIdentity(in.Rel)
	if !ok || rel != in.Rel || in.ServerID == "" || in.RepoID == "" ||
		in.RepoURL == "" || in.Revision < 1 || !filepath.IsAbs(in.WC) || filepath.Clean(in.WC) != in.WC {
		return errors.New("invalid Explorer release identity")
	}
	if parsed, err := uuid.Parse(in.RepoUUID); err != nil || parsed.String() != in.RepoUUID {
		return errors.New("release requires the actual SVN repository UUID")
	}
	return nil
}

func validateAnchorReleaseStore(store, wc string) error {
	if !filepath.IsAbs(store) || filepath.Clean(store) != store || strings.HasPrefix(store, `\\`) {
		return errors.New("release storage needs an explicit canonical local directory")
	}
	rel, err := filepath.Rel(wc, store)
	if err != nil {
		if !strings.EqualFold(filepath.VolumeName(store), filepath.VolumeName(wc)) {
			return nil // A different local volume is outside the WC.
		}
		return err
	}
	if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return errors.New("release copy must be outside the WC")
	}
	return nil
}

func (j *anchorReleaseJournal) validate() error {
	if err := validateAnchorReleaseIdentity(j.identity); err != nil {
		return err
	}
	if err := validateAnchorReleaseStore(j.store, j.identity.WC); err != nil {
		return err
	}
	if parsed, err := uuid.Parse(j.id); err != nil || parsed.String() != j.id {
		return errors.New("invalid release transaction ID")
	}
	return nil
}

func anchorReleaseID(info windows.ByHandleFileInformation) anchorReleaseFileID {
	return anchorReleaseFileID{info.VolumeSerialNumber, uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)}
}

func anchorReleaseNativePath(path string) string {
	if strings.HasPrefix(path, `\\?\`) {
		return path
	}
	return `\\?\` + filepath.Clean(path)
}

// Guards every directory component through the final directory. Junctions,
// symlinks and remote paths refuse. The one admitted reparse directory is the
// registered WC root or a Cloud Files directory whose opened handle belongs
// to that exact guarded root. No provider-name or reparse-tag-only admission.
func guardAnchorReleaseDirectories(path, wcRoot string) ([]windows.Handle, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.HasPrefix(path, `\\`) {
		return nil, errors.New("release storage needs a canonical local directory")
	}
	var paths []string
	for p := path; ; p = filepath.Dir(p) {
		paths = append(paths, p)
		if p == filepath.Dir(p) {
			break
		}
	}
	var guards []windows.Handle
	var point windows.ByHandleFileInformation
	pointFound := false
	for i := len(paths) - 1; i >= 0; i-- {
		wide, err := windows.UTF16PtrFromString(anchorReleaseNativePath(paths[i]))
		if err != nil {
			closeAnchorReleaseGuards(guards)
			return nil, err
		}
		// Attribute-only handles do NOT enforce rename denial on Windows
		// (native RED/GREEN). A read/list access handle does; do not enumerate
		// it or read directory contents through the Cloud Files filter.
		h, err := windows.CreateFile(wide, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
			nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
		if err == nil {
			var info windows.ByHandleFileInformation
			err = windows.GetFileInformationByHandle(h, &info)
			if err == nil && cloudfiles.IsSyncRoot(paths[i]) {
				// A registered root may have no REPARSE_POINT after full
				// population. It is still not an ordinary backup directory.
				if !strings.EqualFold(paths[i], wcRoot) {
					err = errors.New("release directory crosses another sync root")
				} else {
					point, pointFound = info, true
				}
			}
			if err == nil && (info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 ||
				(info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 &&
					!(pointFound && anchorReleaseCloudDirectory(h, info, point)))) {
				err = errors.New("release directory is not ordinary or belongs to another sync root")
			}
			guards = append(guards, h)
		}
		if err != nil {
			closeAnchorReleaseGuards(guards)
			return nil, err
		}
	}
	return guards, nil
}

var anchorReleaseRootInfo = windows.NewLazySystemDLL("cldapi.dll").NewProc("CfGetSyncRootInfoByHandle")

// CF_SYNC_ROOT_BASIC_INFO is one LARGE_INTEGER (cfapi.h). Inspect the actual
// opened object without reading directory contents or asking for hydration.
func anchorReleaseCloudDirectory(h windows.Handle, info, point windows.ByHandleFileInformation) bool {
	if anchorReleaseRootInfo.Find() != nil || info.VolumeSerialNumber != point.VolumeSerialNumber {
		return false
	}
	var tag struct{ Attributes, Tag uint32 }
	if err := windows.GetFileInformationByHandleEx(h, windows.FileAttributeTagInfo, (*byte)(unsafe.Pointer(&tag)), uint32(unsafe.Sizeof(tag))); err != nil ||
		tag.Tag&0xffff0fff != 0x9000001a {
		return false
	}
	var rootID int64
	var returned uint32
	hr, _, _ := anchorReleaseRootInfo.Call(uintptr(h), 0, uintptr(unsafe.Pointer(&rootID)), unsafe.Sizeof(rootID), uintptr(unsafe.Pointer(&returned)))
	return int32(hr) >= 0 && returned >= uint32(unsafe.Sizeof(rootID)) &&
		uint64(rootID) == uint64(point.FileIndexHigh)<<32|uint64(point.FileIndexLow)
}

func closeAnchorReleaseGuards(guards []windows.Handle) {
	for i := len(guards) - 1; i >= 0; i-- {
		_ = windows.CloseHandle(guards[i])
	}
}

// Admission is metadata-only before GENERIC_READ, so no remote bytes are
// requested. The data handle then denies write and delete until it closes.
func openAnchorReleaseFile(path string, localPlaceholder bool) (*os.File, windows.ByHandleFileInformation, error) {
	var info windows.ByHandleFileInformation
	wide, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, info, err
	}
	meta, err := windows.CreateFile(wide, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, info, err
	}
	defer windows.CloseHandle(meta)
	err = windows.GetFileInformationByHandle(meta, &info)
	forbidden := uint32(windows.FILE_ATTRIBUTE_DIRECTORY | windows.FILE_ATTRIBUTE_OFFLINE | 0x00040000 | 0x00400000)
	if !localPlaceholder {
		forbidden |= windows.FILE_ATTRIBUTE_REPARSE_POINT
	}
	if err == nil && (info.FileAttributes&forbidden != 0 || info.NumberOfLinks != 1) {
		err = errors.New("release requires a single-link fully local file")
	}
	if err == nil && localPlaceholder {
		managed, _ := cloudfiles.LocalState(path)
		if !managed {
			err = errors.New("release source lacks a fully local FileES marker")
		}
	}
	if err != nil {
		return nil, info, err
	}
	h, err := windows.CreateFile(wide, windows.GENERIC_READ, windows.FILE_SHARE_READ,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, info, err
	}
	var guarded windows.ByHandleFileInformation
	err = windows.GetFileInformationByHandle(h, &guarded)
	if err == nil && (anchorReleaseID(guarded) != anchorReleaseID(info) || guarded.FileAttributes&forbidden != 0 || guarded.NumberOfLinks != 1) {
		err = errors.New("release file changed during admission")
	}
	if err != nil {
		_ = windows.CloseHandle(h)
		return nil, info, err
	}
	return os.NewFile(uintptr(h), path), guarded, nil
}

type anchorReleaseReader struct {
	ctx context.Context
	r   io.Reader
}

func (r anchorReleaseReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// SHA is over all bytes, not the file's size/mtime cache. Size+1 also rejects
// growth while reading without an unbounded allocation.
func hashAnchorRelease(ctx context.Context, src io.Reader, dst io.Writer, size int64) (string, error) {
	if size < 0 || size == int64(^uint64(0)>>1) {
		return "", errors.New("invalid release byte count")
	}
	h := sha256.New()
	writer := io.Writer(h)
	if dst != nil {
		writer = io.MultiWriter(dst, h)
	}
	n, err := io.CopyBuffer(writer, anchorReleaseReader{ctx, io.LimitReader(src, size+1)}, make([]byte, 32*1024))
	if err != nil {
		return "", err
	}
	if n != size {
		return "", errors.New("release byte count changed")
	}
	return hex.EncodeToString(h.Sum(nil)), ctx.Err()
}

func writeAnchorReleaseRecord(dir string, index int, record anchorReleaseRecord) error {
	return writeAnchorReleaseJSON(dir, index, record)
}

func writeAnchorReleaseJSON(dir string, index int, value any) error {
	return writeAnchorReleaseJSONFile(dir, fmt.Sprintf("%02d.json", index), value)
}

func writeAnchorReleaseJSONFile(dir, name string, value any) error {
	return writeAnchorReleaseJSONFileLimit(dir, name, value, 16*1024)
}

// Internal immutable write; release records retain their original 16 KiB bound.
// Tree observations use a separate explicit bound, never a value from IPC.
func writeAnchorReleaseJSONFileLimit(dir, name string, value any, limit int) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if limit <= 0 || len(raw) > limit {
		return errors.New("release record exceeds size limit")
	}
	f, err := os.CreateTemp(dir, ".pending-*")
	if err != nil {
		return err
	}
	// A failed write is retained for diagnosis; it is never a phase receipt.
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	from, err := windows.UTF16PtrFromString(f.Name())
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(filepath.Join(dir, name))
	if err != nil {
		return err
	}
	// No replacement. This is the existing Windows write-through rename pattern,
	// not a claim about storage hardware surviving power failure.
	return windows.MoveFileEx(from, to, windows.MOVEFILE_WRITE_THROUGH)
}

// Caller must hold its running WC guard and obtain the revision/repo identity
// from SVN, not from Shell in-sync. inspect is the real metadata-only helper
// check for this exact root and path, repeated while the byte guard is held.
func prepareAnchorReleaseJournal(ctx context.Context, store string, identity anchorReleaseIdentity,
	inspect func(context.Context) (cfapiAnswer, error)) (*anchorReleaseJournal, error) {
	return prepareAnchorPreservation(ctx, store, identity, inspect, nil)
}

// ordinary is supplied only by a confirmed, native file-remove observation.
func prepareAnchorPreservation(ctx context.Context, store string, identity anchorReleaseIdentity,
	inspect func(context.Context) (cfapiAnswer, error), ordinary *anchorRecoveryFile) (journal *anchorReleaseJournal, outcome error) {
	if err := validateAnchorReleaseIdentity(identity); err != nil {
		return nil, err
	}
	if inspect == nil {
		return nil, errors.New("release needs explicit storage and metadata inspection")
	}
	if err := validateAnchorReleaseStore(store, identity.WC); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sourceGuards, err := guardAnchorReleaseDirectories(filepath.Dir(filepath.Join(identity.WC, identity.Rel)), identity.WC)
	if err != nil {
		return nil, err
	}
	defer closeAnchorReleaseGuards(sourceGuards)
	storeGuards, err := guardAnchorReleaseDirectories(store, "")
	if err != nil {
		return nil, err
	}
	defer closeAnchorReleaseGuards(storeGuards)
	state, err := inspect(ctx)
	if err != nil {
		return nil, err
	}
	usn, numberErr := strconv.ParseInt(state.USN, 10, 64)
	if numberErr == nil && usn > 0 && state.OK && state.Placeholder && state.Local && !state.Partial && !state.InSync {
		return nil, fmt.Errorf("%w: source awaits publication", errAnchorReleaseMetadataBusy)
	}
	compatible := anchorRetainedMetadataCompatible
	if ordinary != nil {
		if !ordinary.matchesOrdinary(state) {
			return nil, errors.New("ordinary recovery file changed")
		}
		compatible = func(a, b cfapiAnswer, size int64) bool {
			return size == ordinary.Node.Size && ordinary.matchesOrdinary(a) && ordinary.matchesOrdinary(b)
		}
	} else if numberErr != nil || usn <= 0 || !state.OK || !state.Placeholder || !state.Local || state.Partial || !state.InSync {
		return nil, errors.New("release source is not a clean full FileES file")
	}
	src, info, err := openAnchorReleaseFile(filepath.Join(identity.WC, identity.Rel), ordinary == nil)
	if err != nil {
		if errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return nil, fmt.Errorf("%w: source is open: %v", errAnchorReleaseMetadataBusy, err)
		}
		return nil, err
	}
	defer src.Close()
	size := int64(uint64(info.FileSizeHigh)<<32 | uint64(info.FileSizeLow))
	if ordinary != nil && moveObjectID(anchorReleaseID(info)) != ordinary.FileID {
		return nil, errors.New("ordinary file replaced")
	}
	guarded, err := inspect(ctx)
	if err != nil {
		return nil, fmt.Errorf("inspect guarded release source: %w", err)
	}
	if !compatible(state, guarded, size) {
		return nil, fmt.Errorf("%w: before copying", errAnchorReleaseMetadataBusy)
	}
	state = guarded
	wide, _ := windows.UTF16PtrFromString(identity.WC)
	root, err := windows.CreateFile(wide, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(root)
	var rootInfo windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(root, &rootInfo); err != nil {
		return nil, err
	}
	id := uuid.NewString()
	dir := filepath.Join(store, id)
	if err := os.Mkdir(dir, 0700); err != nil {
		return nil, err
	}
	dirGuards, err := guardAnchorReleaseDirectories(dir, "")
	if err != nil {
		return nil, err
	}
	prepared := false
	defer func() {
		closeAnchorReleaseGuards(dirGuards)
		// Only our uncommitted copy exists here: no journal, fence or request.
		// Other failures preserve evidence; known pre-effect retry retires it.
		if !prepared && errors.Is(outcome, errAnchorReleaseMetadataBusy) {
			if err := os.Remove(filepath.Join(dir, "data.bin")); err != nil && !os.IsNotExist(err) {
				outcome = fmt.Errorf("could not retire pre-effect temporary copy: %v; %v", err, outcome)
				return
			}
			if err := os.Remove(dir); err != nil {
				outcome = fmt.Errorf("could not retire pre-effect temporary directory: %v; %v", err, outcome)
			}
		}
	}()
	dst, err := os.OpenFile(filepath.Join(dir, "data.bin"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	digest, err := hashAnchorRelease(ctx, src, dst, size)
	if err == nil {
		err = dst.Sync()
	}
	err = errors.Join(err, dst.Close())
	if err != nil {
		return nil, err
	}
	after, err := inspect(ctx)
	if err != nil {
		return nil, fmt.Errorf("inspect retained release source: %w", err)
	}
	if !compatible(state, after, size) {
		return nil, fmt.Errorf("%w: while retaining bytes", errAnchorReleaseMetadataBusy)
	}
	if ordinary != nil && digest != ordinary.SHA256 {
		return nil, fmt.Errorf("%w: ordinary file content changed", errAnchorReleaseMetadataBusy)
	}
	if after.USN != state.USN {
		// Do not substitute a later USN based merely on flags or timestamp.
		// Re-read the same pinned object and verify every retained byte.
		if _, err := src.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		verified, err := hashAnchorRelease(ctx, src, nil, size)
		if err != nil || verified != digest {
			return nil, errors.Join(err, errors.New("release bytes changed while retaining"))
		}
		confirmed, err := inspect(ctx)
		if err != nil {
			return nil, err
		}
		if !sameAnchorReleaseState(confirmed, after) || !anchorRetainedMetadataCompatible(after, confirmed, size) {
			return nil, fmt.Errorf("%w: after byte verification", errAnchorReleaseMetadataBusy)
		}
		after = confirmed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	record := anchorReleaseRecord{Version: 2, ID: id, Identity: identity, Root: anchorReleaseID(rootInfo),
		Source: anchorReleaseID(info), USN: after.USN, Ordinary: ordinary != nil, Size: size, SHA256: digest, Phase: anchorReleasePhases[0]}
	if err := writeAnchorReleaseRecord(dir, 0, record); err != nil {
		return nil, err
	}
	prepared = true
	return &anchorReleaseJournal{store: store, identity: identity, id: id}, nil
}

func readAnchorReleaseRecord(ctx context.Context, path string) (anchorReleaseRecord, error) {
	var record anchorReleaseRecord
	f, info, err := openAnchorReleaseFile(path, false)
	if err != nil {
		return record, err
	}
	defer f.Close()
	if info.FileSizeHigh != 0 || info.FileSizeLow > 16*1024 {
		return record, errors.New("release record exceeds size limit")
	}
	decoder := json.NewDecoder(anchorReleaseReader{ctx, io.LimitReader(f, 16*1024+1)})
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil {
		return record, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return record, errors.New("release record has trailing data")
	}
	return record, nil
}

// A fresh journal object after process restart still requires the caller's
// expected identity. Stored paths never authorize access to another WC.
func (j *anchorReleaseJournal) inspect(ctx context.Context) (anchorReleaseRecord, error) {
	record, err := j.inspectRecords(ctx)
	if err != nil {
		return record, err
	}
	guards, err := guardAnchorReleaseDirectories(filepath.Join(j.store, j.id), "")
	if err != nil {
		return record, err
	}
	defer closeAnchorReleaseGuards(guards)
	data, _, err := openAnchorReleaseFile(filepath.Join(j.store, j.id, "data.bin"), false)
	if err != nil {
		return record, err
	}
	defer data.Close()
	digest, err := hashAnchorRelease(ctx, data, nil, record.Size)
	if err != nil {
		return record, err
	}
	if digest != record.SHA256 {
		return record, errors.New("retained bytes do not match the release evidence")
	}
	return record, ctx.Err()
}

// Metadata-only variant used solely to finish an already verified retirement
// after deletion. It never authorizes any prepare/exclude/restore operation.
func (j *anchorReleaseJournal) inspectRecords(ctx context.Context) (anchorReleaseRecord, error) {
	if err := j.validate(); err != nil {
		return anchorReleaseRecord{}, err
	}
	dir := filepath.Join(j.store, j.id)
	guards, err := guardAnchorReleaseDirectories(dir, "")
	if err != nil {
		return anchorReleaseRecord{}, err
	}
	defer closeAnchorReleaseGuards(guards)
	record, err := readAnchorReleaseRecord(ctx, filepath.Join(dir, "00.json"))
	if err != nil {
		return record, err
	}
	if record.Version != 2 || record.ID != j.id || record.Identity != j.identity || record.Phase != anchorReleasePhases[0] ||
		record.Size < 0 || record.Size == int64(^uint64(0)>>1) || record.Source.Index == 0 || record.Root.Index == 0 {
		return record, errors.New("release evidence belongs to another transaction, WC or repository")
	}
	if usn, err := strconv.ParseInt(record.USN, 10, 64); err != nil || usn <= 0 {
		return record, errors.New("invalid retained USN")
	}
	if digest, err := hex.DecodeString(record.SHA256); err != nil || len(digest) != sha256.Size {
		return record, errors.New("invalid retained digest")
	}
	wide, _ := windows.UTF16PtrFromString(j.identity.WC)
	h, err := windows.CreateFile(wide, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return record, err
	}
	var rootInfo windows.ByHandleFileInformation
	err = windows.GetFileInformationByHandle(h, &rootInfo)
	_ = windows.CloseHandle(h)
	if err != nil || anchorReleaseID(rootInfo) != record.Root {
		return record, errors.New("release WC root was replaced")
	}
	for i := 1; i < len(anchorReleasePhases); i++ {
		next, err := readAnchorReleaseRecord(ctx, filepath.Join(dir, fmt.Sprintf("%02d.json", i)))
		if os.IsNotExist(err) || errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			for k := i + 1; k < len(anchorReleasePhases); k++ {
				if _, err := os.Lstat(filepath.Join(dir, fmt.Sprintf("%02d.json", k))); !os.IsNotExist(err) {
					return record, errors.New("release phase history has a gap")
				}
			}
			break
		}
		if err != nil {
			return record, err
		}
		expected := record
		expected.Phase = anchorReleasePhases[i]
		if next != expected {
			return record, errors.New("release phase identity changed")
		}
		record = next
	}
	return record, ctx.Err()
}

// This grants no authority to retry an effect. The future coordinator writes
// the REQUEST before each effect and must inspect the result on interruption.
// Immutable no-replace records arbitrate duplicate writers; no phase can be
// skipped or turned into "success". All copies remain, including failed writes.
func (j *anchorReleaseJournal) request(ctx context.Context, phase string) error {
	if err := j.validate(); err != nil {
		return err
	}
	dir := filepath.Join(j.store, j.id)
	guards, err := guardAnchorReleaseDirectories(dir, "")
	if err != nil {
		return err
	}
	defer closeAnchorReleaseGuards(guards)
	record, err := j.inspect(ctx)
	if err != nil {
		return err
	}
	for i := 1; i < len(anchorReleasePhases); i++ {
		if phase == anchorReleasePhases[i] && record.Phase == anchorReleasePhases[i-1] {
			if err := ctx.Err(); err != nil {
				return err
			}
			record.Phase = phase
			return writeAnchorReleaseRecord(dir, i, record)
		}
	}
	return errors.New("release request is duplicate, out of order or unsupported")
}
