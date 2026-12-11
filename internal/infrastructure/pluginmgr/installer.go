package pluginmgr

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/awf-project/cli/pkg/httpx"
	"github.com/awf-project/cli/pkg/registry"
)

// PluginSource represents the origin and installation metadata of an external plugin.
// Serialized to PluginState.SourceData for persistence.
type PluginSource struct {
	Repository  string    `json:"repository"` // e.g., "owner/repo"
	Version     string    `json:"version"`    // e.g., "1.2.3"
	InstalledAt time.Time `json:"installed_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// PluginInstaller handles downloading, verifying, extracting, and atomically installing plugins
// from GitHub releases.
type PluginInstaller struct {
	client httpx.HTTPDoer
}

type PreparedInstall struct {
	mu              sync.Mutex
	stagingDir      string
	targetDir       string
	workspaceDir    string
	recordPath      string
	backupPath      string
	ownedParentDirs []string
	binaryChecksum  string
	ownsStaging     bool
	consumed        bool
	removeAll       func(string) error
	remove          func(string) error
	rename          func(string, string) error
}

type installTransaction struct {
	Version   int    `json:"version"`
	Target    string `json:"target"`
	Stage     string `json:"stage"`
	Backup    string `json:"backup,omitempty"`
	Phase     string `json:"phase"`
	HadTarget bool   `json:"had_target"`
}

type installerError struct {
	message string
	cause   error
}

const (
	transactionVersion   = 1
	transactionPending   = "pending"
	transactionCommitted = "committed"
)

var errPreparedInstallConsumed = errors.New("prepared plugin installation already consumed")

// CommittedCleanupError reports cleanup that failed after state finalization
// made an installation durable. Its message is deliberately stable and omits
// transaction paths and other preparation details; callers can inspect the
// underlying cleanup failure with errors.Is or errors.As.
type CommittedCleanupError struct {
	cause error
}

func (e *CommittedCleanupError) Error() string {
	return "plugin installation committed; cleanup incomplete"
}

func (e *CommittedCleanupError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *CommittedCleanupError) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, e.Error()) //nolint:errcheck // fmt.Formatter owns the writer and does not expose write failures.
}

func (e *installerError) Error() string {
	return e.message
}

func (e *installerError) Unwrap() error {
	return e.cause
}

func (e *installerError) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, e.message) //nolint:errcheck // fmt.Formatter owns the writer and does not expose write failures.
}

func newInstallerError(stage string, cause error) error {
	if cause == nil {
		return nil
	}
	redacted := httpx.RedactError(cause)
	return &installerError{message: stage + ": " + redacted.Error(), cause: redacted}
}

// NewPluginInstaller creates a new PluginInstaller with optional client injection.
// If client is nil, uses a default *http.Client.
func NewPluginInstaller(optionalClient ...httpx.HTTPDoer) *PluginInstaller {
	if len(optionalClient) > 0 && optionalClient[0] != nil {
		return &PluginInstaller{client: optionalClient[0]}
	}
	return &PluginInstaller{
		client: &http.Client{Timeout: 30 * time.Second},
	}
}

// AtomicInstall performs an atomic installation by moving a temp directory to the final location.
// tempDir: temporary directory with extracted plugin files
// targetDir: final plugin installation directory
// Returns error if installation fails; targetDir is rolled back on failure.
func (pi *PluginInstaller) AtomicInstall(tempDir, targetDir string) error {
	if _, err := os.Stat(targetDir); err == nil {
		return fmt.Errorf("plugin directory already exists: %s", targetDir)
	}

	parentDir := filepath.Dir(targetDir)
	if err := os.MkdirAll(parentDir, 0o750); err != nil {
		return fmt.Errorf("failed to create parent directory: %w", err)
	}

	if err := os.Rename(tempDir, targetDir); err != nil {
		return fmt.Errorf("failed to move plugin to target directory: %w", err)
	}

	return nil
}

// ValidateManifest checks that a plugin directory contains a valid manifest file.
// dir: plugin directory to validate
// Returns error if manifest is missing or invalid.
func (pi *PluginInstaller) ValidateManifest(dir string) error {
	manifestPath := filepath.Join(dir, ManifestFileName)
	if _, err := os.Stat(manifestPath); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("manifest file not found: %s", ManifestFileName)
		}
		return fmt.Errorf("failed to access manifest file: %w", err)
	}
	return nil
}

func (pi *PluginInstaller) ensurePluginBinaryExecutable(tempDir, targetDir string) error {
	binaryPath := filepath.Join(tempDir, filepath.Base(PluginBinaryPath(targetDir)))

	info, err := os.Stat(binaryPath)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("plugin executable not found")
		}
		return fmt.Errorf("inspect plugin binary: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("plugin executable is not a regular file")
	}

	mode := info.Mode()
	if mode&0o111 != 0 {
		return nil
	}
	if err := os.Chmod(binaryPath, mode|0o755); err != nil { //nolint:gosec // plugin binaries must be executable by AWF after extraction
		return fmt.Errorf("make plugin binary executable: %w", err)
	}

	return nil
}

// Install downloads, verifies, extracts, and installs a plugin.
// Performs atomic installation with rollback on failure.
// Validates manifest exists after extraction.
// Rejects installation if plugin already exists (unless force=true).
//
// ctx: context for cancellation
// url: download URL of plugin archive
// checksum: expected SHA-256 checksum (hex string)
// targetDir: directory where plugin will be installed
// force: if true, overwrites existing plugin directory
//
// Returns error if:
// - Plugin already exists and force=false
// - Download fails
// - Checksum verification fails
// - Extraction fails
// - Manifest validation fails
// - Installation fails
func (pi *PluginInstaller) Install(ctx context.Context, url, checksum, targetDir string, force bool) error {
	prepared, err := pi.PrepareInstall(ctx, url, checksum, targetDir)
	if err != nil {
		return err
	}
	return prepared.Commit(ctx, force, nil)
}

func (pi *PluginInstaller) PrepareInstall(ctx context.Context, url, checksum, targetDir string) (*PreparedInstall, error) {
	if err := ctx.Err(); err != nil {
		return nil, newInstallerError("prepare plugin installation", err)
	}
	if targetDir == "" || filepath.Clean(targetDir) == "." {
		return nil, errors.New("invalid plugin target")
	}

	target, err := filepath.Abs(filepath.Clean(targetDir))
	if err != nil {
		return nil, newInstallerError("resolve plugin target", err)
	}
	if filepath.Base(target) == string(filepath.Separator) || filepath.Base(target) == "." {
		return nil, errors.New("invalid plugin target")
	}
	data, err := registry.Download(ctx, pi.client, url)
	if err != nil {
		return nil, newInstallerError("download plugin", err)
	}
	if checksumErr := registry.VerifyChecksum(data, checksum); checksumErr != nil {
		return nil, newInstallerError("verify plugin checksum", checksumErr)
	}

	ownedParentDirs, mkdirErr := createMissingDirectories(filepath.Dir(target), 0o750)
	if mkdirErr != nil {
		return nil, newInstallerError("create plugin target parent", mkdirErr)
	}
	// Resolve after creation so aliases with previously missing parents also
	// share the transaction workspace and its recovery record.
	parent, err := filepath.EvalSymlinks(filepath.Dir(target))
	if err != nil {
		return nil, errors.Join(newInstallerError("resolve plugin target parent", err),
			newInstallerError("clean plugin target parents", removeOwnedDirectories(ownedParentDirs)))
	}
	target = filepath.Join(parent, filepath.Base(target))
	workspace, recordPath, backupPath := transactionPaths(target)
	if workspaceErr := ensureTransactionWorkspace(filepath.Dir(target), workspace); workspaceErr != nil {
		return nil, errors.Join(
			newInstallerError("create plugin preparation workspace", workspaceErr),
			newInstallerError("clean plugin target parents", removeOwnedDirectories(ownedParentDirs)),
		)
	}
	stage, err := os.MkdirTemp(workspace, "prepared-")
	if err != nil {
		return nil, errors.Join(
			newInstallerError("create plugin preparation stage", err),
			newInstallerError("clean plugin preparation workspace", removeEmptyWorkspace(workspace)),
			newInstallerError("clean plugin target parents", removeOwnedDirectories(ownedParentDirs)),
		)
	}

	abort := func(stageErr error) (*PreparedInstall, error) {
		cleanupErr := os.RemoveAll(stage)
		workspaceErr := removeEmptyWorkspace(workspace)
		parentErr := removeOwnedDirectories(ownedParentDirs)
		if cleanupErr != nil {
			stageErr = errors.Join(stageErr, newInstallerError("clean plugin preparation", cleanupErr))
		}
		if workspaceErr != nil {
			stageErr = errors.Join(stageErr, newInstallerError("clean plugin preparation workspace", workspaceErr))
		}
		if parentErr != nil {
			stageErr = errors.Join(stageErr, newInstallerError("clean plugin target parents", parentErr))
		}
		return nil, stageErr
	}

	if extractErr := registry.ExtractTarGz(data, stage); extractErr != nil {
		return abort(newInstallerError("extract plugin archive", extractErr))
	}
	if manifestErr := pi.ValidateManifest(stage); manifestErr != nil {
		return abort(newInstallerError("validate plugin manifest", manifestErr))
	}
	if executableErr := pi.ensurePluginBinaryExecutable(stage, target); executableErr != nil {
		return abort(newInstallerError("prepare plugin executable", executableErr))
	}
	binaryChecksum, err := fileSHA256(filepath.Join(stage, filepath.Base(PluginBinaryPath(target))))
	if err != nil {
		return abort(newInstallerError("hash plugin executable", err))
	}

	return &PreparedInstall{
		stagingDir:      stage,
		targetDir:       target,
		workspaceDir:    workspace,
		recordPath:      recordPath,
		backupPath:      backupPath,
		ownedParentDirs: ownedParentDirs,
		binaryChecksum:  binaryChecksum,
		ownsStaging:     true,
		removeAll:       os.RemoveAll,
		remove:          os.Remove,
		rename:          os.Rename,
	}, nil
}

func (prepared *PreparedInstall) BinaryChecksum() string {
	return prepared.binaryChecksum
}

func (prepared *PreparedInstall) Commit(
	ctx context.Context,
	force bool,
	finalize func(context.Context) error,
) (resultErr error) {
	if prepared == nil {
		return errors.New("prepared plugin installation is nil")
	}
	if err := prepared.consume(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(newInstallerError("commit plugin installation", err), prepared.discardStage())
	}

	// Every waiting commit owns a stage inside this per-target workspace.
	// Cleanup can remove the directory only once the last stage is consumed.
	lockFile, err := acquireInstallDirectoryLock(ctx, prepared.workspaceDir)
	if err != nil {
		return errors.Join(newInstallerError("lock plugin target", err), prepared.discardStage())
	}
	defer func() {
		if releaseErr := lockFile.Close(); releaseErr != nil {
			resultErr = errors.Join(resultErr, newInstallerError("release plugin target lock", releaseErr))
		}
	}()

	if contextErr := ctx.Err(); contextErr != nil {
		return errors.Join(newInstallerError("commit plugin installation", contextErr), prepared.discardStage())
	}
	if workspaceErr := validateTransactionWorkspace(filepath.Dir(prepared.targetDir), prepared.workspaceDir); workspaceErr != nil {
		return newInstallerError("validate plugin transaction workspace", workspaceErr)
	}
	if recoveryErr := prepared.recoverTransaction(); recoveryErr != nil {
		return errors.Join(recoveryErr, prepared.discardStage())
	}

	targetExists, err := pathExists(prepared.targetDir)
	if err != nil {
		return errors.Join(newInstallerError("inspect plugin target", err), prepared.discardStage())
	}
	if targetExists && !force {
		return errors.Join(
			fmt.Errorf("plugin already exists at %s", prepared.targetDir),
			prepared.discardStage(),
		)
	}

	record := installTransaction{
		Version:   transactionVersion,
		Target:    prepared.targetDir,
		Stage:     prepared.stagingDir,
		Phase:     transactionPending,
		HadTarget: targetExists,
	}
	if targetExists {
		record.Backup = prepared.backupPath
		backupExists, inspectErr := pathExists(record.Backup)
		if inspectErr != nil {
			return errors.Join(newInstallerError("inspect plugin recovery backup", inspectErr), prepared.discardStage())
		}
		if backupExists {
			return errors.Join(errors.New("plugin installation recovery evidence is inconsistent"), prepared.discardStage())
		}
	}
	if err := writeTransactionRecord(prepared.recordPath, &record); err != nil {
		return errors.Join(newInstallerError("record pending plugin installation", err), prepared.discardStage())
	}

	if targetExists {
		if err := prepared.rename(prepared.targetDir, record.Backup); err != nil {
			return prepared.abortBeforePublication(newInstallerError("preserve existing plugin", err))
		}
	}
	if err := prepared.rename(prepared.stagingDir, prepared.targetDir); err != nil {
		return prepared.rollbackPublication(&record, newInstallerError("publish plugin installation", err), false)
	}
	prepared.ownsStaging = false

	if err := ctx.Err(); err != nil {
		return prepared.rollbackPublication(&record, newInstallerError("finalize plugin installation", err), true)
	}
	if finalize != nil {
		if err := finalize(ctx); err != nil {
			return prepared.rollbackPublication(&record, newInstallerError("finalize plugin installation", err), true)
		}
	}

	record.Phase = transactionCommitted
	if err := writeTransactionRecord(prepared.recordPath, &record); err != nil {
		return &CommittedCleanupError{cause: newInstallerError("record committed plugin installation", err)}
	}
	if err := prepared.cleanupCommitted(&record); err != nil {
		return &CommittedCleanupError{cause: err}
	}
	return nil
}

func (prepared *PreparedInstall) consume() error {
	prepared.mu.Lock()
	defer prepared.mu.Unlock()
	if prepared.consumed {
		return errPreparedInstallConsumed
	}
	prepared.consumed = true
	return nil
}

func (prepared *PreparedInstall) discardStage() error {
	if !prepared.ownsStaging {
		return nil
	}
	if err := prepared.removeAll(prepared.stagingDir); err != nil {
		return newInstallerError("clean plugin preparation", err)
	}
	prepared.ownsStaging = false
	return errors.Join(
		newInstallerError("clean plugin preparation workspace", removeEmptyWorkspace(prepared.workspaceDir)),
		newInstallerError("clean plugin target parents", removeOwnedDirectories(prepared.ownedParentDirs)),
	)
}

func (prepared *PreparedInstall) abortBeforePublication(cause error) error {
	cleanupErr := prepared.discardStage()
	if cleanupErr == nil {
		if err := os.Remove(prepared.recordPath); err != nil && !os.IsNotExist(err) {
			cleanupErr = errors.Join(cleanupErr, newInstallerError("clean plugin transaction record", err))
		}
	}
	if err := removeEmptyWorkspace(prepared.workspaceDir); err != nil {
		cleanupErr = errors.Join(cleanupErr, newInstallerError("clean plugin transaction workspace", err))
	}
	return errors.Join(cause, cleanupErr)
}

func (prepared *PreparedInstall) rollbackPublication(
	record *installTransaction,
	cause error,
	published bool,
) error {
	var rollbackErr error
	restoreBackup := record.HadTarget
	if published {
		if err := prepared.removeAll(prepared.targetDir); err != nil {
			rollbackErr = errors.Join(rollbackErr, newInstallerError("remove published plugin during rollback", err))
			restoreBackup = false
		}
	}
	if restoreBackup {
		if err := prepared.rename(record.Backup, prepared.targetDir); err != nil {
			rollbackErr = errors.Join(rollbackErr, newInstallerError("restore previous plugin", err))
		}
	}

	if err := prepared.removeAll(record.Stage); err != nil {
		rollbackErr = errors.Join(rollbackErr, newInstallerError("clean plugin stage after rollback", err))
	}

	if rollbackErr == nil {
		if err := os.Remove(prepared.recordPath); err != nil && !os.IsNotExist(err) {
			rollbackErr = newInstallerError("clean plugin transaction record", err)
		}
	}
	if rollbackErr == nil {
		if err := removeEmptyWorkspace(prepared.workspaceDir); err != nil {
			rollbackErr = newInstallerError("clean plugin transaction workspace", err)
		}
	}
	if err := removeOwnedDirectories(prepared.ownedParentDirs); err != nil {
		rollbackErr = errors.Join(rollbackErr, newInstallerError("clean plugin target parents", err))
	}
	return errors.Join(cause, rollbackErr)
}

func (prepared *PreparedInstall) recoverTransaction() error {
	record, err := readTransactionRecord(prepared.recordPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return newInstallerError("read plugin recovery record", err)
	}
	if err := prepared.validateTransaction(&record); err != nil {
		return newInstallerError("validate plugin recovery record", err)
	}

	switch record.Phase {
	case transactionPending:
		return prepared.recoverPending(&record)
	case transactionCommitted:
		targetExists, inspectErr := pathExists(prepared.targetDir)
		if inspectErr != nil {
			return newInstallerError("inspect committed plugin target", inspectErr)
		}
		if !targetExists {
			return errors.New("plugin installation recovery evidence is inconsistent")
		}
		if err := prepared.cleanupCommitted(&record); err != nil {
			return &CommittedCleanupError{cause: err}
		}
		return nil
	default:
		return errors.New("plugin installation recovery record has an invalid phase")
	}
}

func (prepared *PreparedInstall) recoverPending(record *installTransaction) error {
	stageExists, err := pathExists(record.Stage)
	if err != nil {
		return newInstallerError("inspect pending plugin stage", err)
	}
	targetExists, err := pathExists(prepared.targetDir)
	if err != nil {
		return newInstallerError("inspect pending plugin target", err)
	}
	backupExists := false
	if record.Backup != "" {
		backupExists, err = pathExists(record.Backup)
		if err != nil {
			return newInstallerError("inspect pending plugin backup", err)
		}
	}

	if !stageExists {
		if targetExists {
			return errors.New("plugin installation requires explicit recovery")
		}
		return errors.New("plugin installation recovery evidence is inconsistent")
	}
	if record.HadTarget {
		if !targetExists && backupExists {
			if err := prepared.rename(record.Backup, prepared.targetDir); err != nil {
				return newInstallerError("restore interrupted plugin installation", err)
			}
		} else if !targetExists || backupExists {
			return errors.New("plugin installation recovery evidence is inconsistent")
		}
	} else if targetExists || backupExists {
		return errors.New("plugin installation recovery evidence is inconsistent")
	}

	if err := prepared.removeAll(record.Stage); err != nil {
		return newInstallerError("discard interrupted plugin stage", err)
	}
	if err := os.Remove(prepared.recordPath); err != nil {
		return newInstallerError("discard interrupted plugin record", err)
	}
	return newInstallerError("clean plugin recovery workspace", removeEmptyWorkspace(prepared.workspaceDir))
}

func (prepared *PreparedInstall) validateTransaction(record *installTransaction) error {
	if record.Version != transactionVersion || filepath.Clean(record.Target) != prepared.targetDir {
		return errors.New("transaction identity mismatch")
	}
	if !ownedPreparationPath(prepared.workspaceDir, record.Stage) {
		return errors.New("transaction stage is not owned")
	}
	if record.HadTarget {
		if filepath.Clean(record.Backup) != prepared.backupPath {
			return errors.New("transaction backup is not owned")
		}
	} else if record.Backup != "" {
		return errors.New("unexpected transaction backup")
	}
	return nil
}

func (prepared *PreparedInstall) cleanupCommitted(record *installTransaction) error {
	var cleanupErr error
	if record.Backup != "" {
		if err := prepared.removeAll(record.Backup); err != nil {
			cleanupErr = errors.Join(cleanupErr, err)
		}
	}
	if err := prepared.removeAll(record.Stage); err != nil {
		cleanupErr = errors.Join(cleanupErr, err)
	}
	if cleanupErr != nil {
		return newInstallerError("clean committed plugin artifacts", cleanupErr)
	}
	if err := prepared.remove(prepared.recordPath); err != nil && !os.IsNotExist(err) {
		return newInstallerError("clean committed plugin record", err)
	}
	if err := removeEmptyWorkspaceWith(prepared.workspaceDir, prepared.remove); err != nil {
		recordErr := writeTransactionRecord(prepared.recordPath, record)
		return newInstallerError("clean committed plugin workspace", errors.Join(err, recordErr))
	}
	return nil
}

func transactionPaths(target string) (workspace, recordPath, backupPath string) {
	digest := sha256.Sum256([]byte(target))
	key := fmt.Sprintf("%x", digest[:])
	workspace = filepath.Join(filepath.Dir(target), ".awf-plugin-transaction-"+key)
	return workspace, filepath.Join(workspace, "transaction.json"), filepath.Join(workspace, "backup")
}

func ownedPreparationPath(workspace, path string) bool {
	relative, err := filepath.Rel(workspace, filepath.Clean(path))
	return err == nil && filepath.Dir(relative) == "." && strings.HasPrefix(filepath.Base(relative), "prepared-")
}

func removeEmptyWorkspace(workspace string) error {
	return removeEmptyWorkspaceWith(workspace, os.Remove)
}

func removeEmptyWorkspaceWith(workspace string, remove func(string) error) error {
	if err := remove(workspace); err != nil && !os.IsNotExist(err) &&
		!errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, syscall.EEXIST) {
		return err
	}
	return nil
}

func ensureTransactionWorkspace(parent, workspace string) error {
	created := false
	if err := os.Mkdir(workspace, 0o700); err != nil {
		if !os.IsExist(err) {
			return err
		}
	} else {
		created = true
	}
	if err := validateTransactionWorkspace(parent, workspace); err != nil {
		if created {
			return errors.Join(err, removeEmptyWorkspace(workspace))
		}
		return err
	}
	return nil
}

func validateTransactionWorkspace(parent, workspace string) error {
	workspaceInfo, err := os.Lstat(workspace)
	if err != nil {
		return err
	}
	if workspaceInfo.Mode()&os.ModeSymlink != 0 || !workspaceInfo.IsDir() {
		return errors.New("plugin transaction workspace is not a private directory")
	}
	if workspaceInfo.Mode().Perm()&0o077 != 0 {
		return errors.New("plugin transaction workspace permissions are not private")
	}
	parentInfo, err := os.Stat(parent)
	if err != nil {
		return err
	}
	parentStat, parentOK := parentInfo.Sys().(*syscall.Stat_t)
	workspaceStat, workspaceOK := workspaceInfo.Sys().(*syscall.Stat_t)
	if !parentOK || !workspaceOK || parentStat.Dev != workspaceStat.Dev {
		return errors.New("plugin transaction workspace is not on the target filesystem")
	}
	if int(workspaceStat.Uid) != os.Geteuid() {
		return errors.New("plugin transaction workspace has an unexpected owner")
	}
	return nil
}

func createMissingDirectories(path string, mode os.FileMode) ([]string, error) {
	missing := make([]string, 0)
	for current := filepath.Clean(path); ; current = filepath.Dir(current) {
		info, err := os.Stat(current)
		if err == nil {
			if !info.IsDir() {
				return nil, syscall.ENOTDIR
			}
			break
		}
		if !os.IsNotExist(err) {
			return nil, err
		}
		missing = append(missing, current)
		if filepath.Dir(current) == current {
			return nil, err
		}
	}

	created := make([]string, 0, len(missing))
	for i := len(missing) - 1; i >= 0; i-- {
		if err := os.Mkdir(missing[i], mode); err != nil {
			if os.IsExist(err) {
				continue
			}
			return created, errors.Join(err, removeOwnedDirectories(created))
		}
		created = append(created, missing[i])
	}
	return created, nil
}

func removeOwnedDirectories(paths []string) error {
	var cleanupErr error
	for i := len(paths) - 1; i >= 0; i-- {
		if err := os.Remove(paths[i]); err != nil && !os.IsNotExist(err) &&
			!errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, syscall.EEXIST) {
			cleanupErr = errors.Join(cleanupErr, err)
		}
	}
	return cleanupErr
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open file: %w", err)
	}
	defer file.Close()

	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", fmt.Errorf("hash file: %w", err)
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}

func writeTransactionRecord(path string, record *installTransaction) error {
	data, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("marshal transaction: %w", err)
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), "record-")
	if err != nil {
		return fmt.Errorf("create transaction record: %w", err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)

	if _, err := temporary.Write(data); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("write transaction record: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("sync transaction record: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close transaction record: %w", err)
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return fmt.Errorf("publish transaction record: %w", err)
	}
	return syncDirectory(filepath.Dir(path))
}

func readTransactionRecord(path string) (installTransaction, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return installTransaction{}, err
	}
	var record installTransaction
	if err := json.Unmarshal(data, &record); err != nil {
		return installTransaction{}, fmt.Errorf("decode transaction record: %w", err)
	}
	return record, nil
}

func syncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open transaction directory: %w", err)
	}
	defer directory.Close()
	if err := directory.Sync(); err != nil {
		return fmt.Errorf("sync transaction directory: %w", err)
	}
	return nil
}

func pathExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

// acquireInstallDirectoryLock locks the directory inode across processes. Closing
// the returned descriptor releases the lock, including on process exit.
func acquireInstallDirectoryLock(ctx context.Context, dir string) (*os.File, error) {
	lock, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	retry := time.NewTicker(10 * time.Millisecond)
	defer retry.Stop()
	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			_ = lock.Close()
			return nil, fmt.Errorf("wait for plugin install lock: %w", ctxErr)
		}
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) //nolint:gosec // file descriptors fit int on supported platforms.
		if err == nil {
			return lock, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EINTR) {
			_ = lock.Close()
			return nil, fmt.Errorf("acquire plugin install lock: %w", err)
		}
		select {
		case <-ctx.Done():
			_ = lock.Close()
			return nil, fmt.Errorf("wait for plugin install lock: %w", ctx.Err())
		case <-retry.C:
		}
	}
}

// roundTripJSON converts a value to another type via JSON marshal/unmarshal round-trip.
func roundTripJSON[From, To any](from From) (To, error) {
	var to To
	data, err := json.Marshal(from)
	if err != nil {
		return to, fmt.Errorf("marshal: %w", err)
	}
	if err := json.Unmarshal(data, &to); err != nil {
		return to, fmt.Errorf("unmarshal: %w", err)
	}
	return to, nil
}

// SourceDataFromPluginSource serializes a PluginSource to the format expected by PluginState.SourceData.
//
//nolint:gocritic // Parameter is 80 bytes but signature required by tests
func SourceDataFromPluginSource(source PluginSource) (map[string]any, error) {
	m, err := roundTripJSON[PluginSource, map[string]any](source)
	if err != nil {
		return nil, fmt.Errorf("convert plugin source to map: %w", err)
	}
	return m, nil
}

// PluginSourceFromSourceData deserializes SourceData from PluginState into a PluginSource.
func PluginSourceFromSourceData(sourceData map[string]any) (PluginSource, error) {
	if sourceData == nil {
		return PluginSource{}, fmt.Errorf("source data is nil")
	}
	source, err := roundTripJSON[map[string]any, PluginSource](sourceData)
	if err != nil {
		return PluginSource{}, fmt.Errorf("convert map to plugin source: %w", err)
	}
	return source, nil
}
