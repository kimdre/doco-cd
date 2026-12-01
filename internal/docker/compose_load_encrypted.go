package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/loader"
	"github.com/compose-spec/compose-go/v2/types"
	"go.yaml.in/yaml/v4"

	"github.com/kimdre/doco-cd/internal/encryption"
	"github.com/kimdre/doco-cd/internal/filesystem"
)

// ErrComposeFileEncrypted means that compose-go loaded a compose file that is still SOPS-encrypted.
var ErrComposeFileEncrypted = errors.New("compose file is still SOPS-encrypted")

// sopsValuePrefix starts every value that SOPS encrypted.
var sopsValuePrefix = []byte("ENC[AES256_GCM,")

// explainEncryptedComposeFile adds SOPS diagnostics to a Compose validation error for an encrypted file.
func explainEncryptedComposeFile(err error) error {
	file := composeValidationFile(err)
	if file == "" {
		return err
	}

	reason, encrypted := encryptedFileReason(file, false)
	if !encrypted {
		return err
	}

	return fmt.Errorf("%w: %s: %s (original error: %w)", ErrComposeFileEncrypted, file, reason, err)
}

// encryptedFileReason reports whether the regular file is still SOPS-encrypted, and why it was not decrypted.
// remote means that a remote resource loader loaded file into its cache.
func encryptedFileReason(file string, remote bool) (string, bool) {
	if !filesystem.IsFile(file) {
		return "", false
	}

	content, err := os.ReadFile(file) // #nosec G304: path is a regular Compose file named by Compose or by an extends entry.
	if err != nil {
		return "", false
	}

	format, encrypted := encryption.DetectFormat(content, file)
	if !encrypted {
		return "", false
	}

	if !encryption.SopsKeyIsSet() {
		return "no SOPS key is configured", true
	}

	// Decrypt the same bytes in memory. Do not modify the source file.
	_, decryptErr := encryption.DecryptContent(content, format)

	switch {
	case decryptErr == nil && remote:
		return "it was not decrypted when doco-cd loaded the remote reference; " +
			"doco-cd decrypts the files of a Git reference when it fetches the repository, and does not decrypt the files of an OCI reference", true
	case decryptErr == nil:
		ignored := filesystem.IgnoreDirs.ToSlice()
		slices.Sort(ignored)

		return fmt.Sprintf("it was not decrypted when doco-cd fetched the source; "+
			"check whether the file is outside the source tree, matches .gitignore, or is in an excluded directory (%s)",
			strings.Join(ignored, ", ")), true
	case encryption.IsKeyUnavailable(decryptErr):
		return fmt.Sprintf("SOPS could not retrieve the data key; check your key or key service access: %v", decryptErr), true
	default:
		return fmt.Sprintf("decryption failed: %v", decryptErr), true
	}
}

// composeValidationFile uses the wrapped cause to find the end of the path.
// A Compose validation error has the form "validating <path>: <cause>".
func composeValidationFile(err error) string {
	for ; err != nil; err = errors.Unwrap(err) {
		msg, ok := strings.CutPrefix(err.Error(), "validating ")
		if !ok {
			continue
		}

		cause := errors.Unwrap(err)
		if cause == nil {
			return ""
		}

		if file, ok := strings.CutSuffix(msg, ": "+cause.Error()); ok && filepath.IsAbs(file) {
			return file
		}
	}

	return ""
}

// checkEncryptedExtendsFiles returns an error when a service of project contains SOPS-encrypted values
// and a file reached through `extends: file:` is still SOPS-encrypted.
//
// compose-go reads only the services section of an extends file and does not validate it,
// so an encrypted extends file loads without an error and its encrypted values become the service configuration.
func checkEncryptedExtendsFiles(ctx context.Context, options *cli.ProjectOptions, project *types.Project) error {
	services, err := json.Marshal(project.Services)
	if err != nil {
		return fmt.Errorf("failed to check services for SOPS-encrypted values: %w", err)
	}

	if !bytes.Contains(services, sopsValuePrefix) {
		return nil
	}

	return findEncryptedExtendsInProject(ctx, options, nil)
}

// explainEncryptedLoadError adds SOPS diagnostics to a Compose load error.
// SOPS stores typed values (int, bool, ports) as strings. compose-go cannot cast them,
// so the load fails before the project exists. The error then names no file.
func explainEncryptedLoadError(ctx context.Context, options *cli.ProjectOptions, err error) error {
	explained := explainEncryptedComposeFile(err)
	if errors.Is(explained, ErrComposeFileEncrypted) || !strings.Contains(err.Error(), string(sopsValuePrefix)) {
		return explained
	}

	if extendsErr := findEncryptedExtendsInProject(ctx, options, err); errors.Is(extendsErr, ErrComposeFileEncrypted) {
		return extendsErr
	}

	return explained
}

// findEncryptedExtendsInProject loads the project without extends and follows each extends entry.
// It returns ErrComposeFileEncrypted for the first SOPS-encrypted file. cause is the load error to wrap, or nil.
func findEncryptedExtendsInProject(ctx context.Context, options *cli.ProjectOptions, cause error) error {
	// Load the project again without applying extends, so that each service keeps its
	// extends entry with the path resolved by compose-go, also in included files.
	// The copy keeps the load options of the first load unchanged.
	extendsOptions := *options

	err := cli.WithLoadOptions(func(o *loader.Options) {
		o.SkipExtends = true
		o.SkipConsistencyCheck = true
	})(&extendsOptions)
	if err != nil {
		return fmt.Errorf("failed to set load options to check extends files: %w", err)
	}

	unextended, err := extendsOptions.LoadProject(ctx)
	if err != nil {
		return fmt.Errorf("failed to load compose project to check extends files: %w", err)
	}

	walk := extendsWalk{ctx: ctx, loaders: options.ResourceLoaders, visited: map[string]bool{}}

	for _, name := range slices.Sorted(maps.Keys(unextended.Services)) {
		extends := unextended.Services[name].Extends
		if extends == nil || extends.File == "" {
			continue
		}

		// compose-go resolves a local extends path to an absolute path, and keeps a remote reference unchanged.
		file, remote := walk.resolve(extends.File, "", "")

		file, remote = walk.find(file, remote, extends.Service)
		if file == "" {
			continue
		}

		reason, _ := encryptedFileReason(file, remote != "")

		source := "reached through extends of service " + name
		if remote != "" {
			source += ", loaded from remote reference " + redactResourceForLog(remote)
		}

		if cause != nil {
			return fmt.Errorf("%w: %s: %s (%s, original error: %w)", ErrComposeFileEncrypted, file, reason, source, cause)
		}

		return fmt.Errorf("%w: %s: %s (%s)", ErrComposeFileEncrypted, file, reason, source)
	}

	return nil
}

// extendsWalk follows `extends: file:` references the same way compose-go loads them.
type extendsWalk struct {
	ctx context.Context
	// loaders are the remote resource loaders of the project options.
	loaders []loader.ResourceLoader
	// visited keys are file and service, separated by a NUL byte.
	visited map[string]bool
}

// resolve returns the local path of the extends file reference ref, and the remote reference that loaded it.
// Like compose-go, it tries the remote resource loaders first and resolves a relative path relative to dir.
// parentRemote is the remote reference that loaded the file in dir, or empty.
// resolve returns an empty path when no loader accepts a relative reference and dir is empty, or when a loader fails.
func (w *extendsWalk) resolve(ref, dir, parentRemote string) (string, string) {
	if filepath.IsAbs(ref) {
		return ref, ""
	}

	for _, l := range w.loaders {
		if !l.Accept(ref) {
			continue
		}

		// The first load of the project loaded the same reference. For a Git reference, Load fetches the ref again
		// and reuses the published artifact. The check runs only after doco-cd found SOPS-encrypted values.
		local, err := l.Load(w.ctx, ref)
		if err != nil {
			return "", ""
		}

		return local, ref
	}

	if dir == "" {
		return "", ""
	}

	return filepath.Join(dir, ref), parentRemote
}

// find returns file and remote if file is still SOPS-encrypted. Otherwise, it follows the extends entry of service in file.
// remote is the remote reference that loaded file, or empty. find returns empty strings when no file is encrypted.
func (w *extendsWalk) find(file, remote, service string) (string, string) {
	key := file + "\x00" + service
	if file == "" || w.visited[key] || !filesystem.IsFile(file) {
		return "", ""
	}

	w.visited[key] = true

	content, err := os.ReadFile(file) // #nosec G304: path is a regular file named by an extends entry.
	if err != nil {
		return "", ""
	}

	if _, encrypted := encryption.DetectFormat(content, file); encrypted {
		return file, remote
	}

	var model struct {
		Services map[string]struct {
			Extends any `yaml:"extends"`
		} `yaml:"services"`
	}

	if err = yaml.Unmarshal(content, &model); err != nil {
		return "", ""
	}

	switch extends := model.Services[service].Extends.(type) {
	case string:
		return w.find(file, remote, extends)
	case map[string]any:
		next, ok := extends["service"].(string)
		if !ok || next == "" {
			return "", ""
		}

		nextFile, nextRemote := file, remote

		if f, ok := extends["file"].(string); ok && f != "" {
			nextFile, nextRemote = w.resolve(f, filepath.Dir(file), remote)
		}

		return w.find(nextFile, nextRemote, next)
	default:
		return "", ""
	}
}
