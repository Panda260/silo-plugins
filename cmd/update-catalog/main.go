// Command update-catalog rebuilds manifest.json, the Silo plugin catalog,
// from the latest GitHub release of every repository in plugins.json.
//
// For each repository it reads the latest published release (no drafts or
// prereleases), downloads every plugin-<os>-<arch> binary, checks it against
// checksums.txt and, when the release is signed, verifies it with
// `gh attestation verify` against Silo's shared release workflow. It then
// reads manifest.json at the verified commit and writes the catalog entry with
// per-binary SHA-256 checksums. A release that fails a check keeps the
// plugin's current entry and fails the run.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-plugins/catalog"
)

const (
	githubAPIVersion = "2022-11-28"
	userAgent        = "panda260-silo-plugins-catalog"
	maxBundleBytes   = 256 << 10
	maxBinaryBytes   = 512 << 20
)

type registry struct {
	Plugins []registryEntry `json:"plugins"`
}

type registryEntry struct {
	Repository string `json:"repository"`
	PluginID   string `json:"plugin_id"`
}

func main() {
	var registryPath, manifestPath string
	flag.StringVar(&registryPath, "registry", "plugins.json", "list of plugin repositories")
	flag.StringVar(&manifestPath, "manifest", "manifest.json", "catalog to write")
	flag.Parse()

	if err := run(context.Background(), registryPath, manifestPath); err != nil {
		fmt.Fprintln(os.Stderr, "update-catalog:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, registryPath, manifestPath string) error {
	reg, err := loadRegistry(registryPath)
	if err != nil {
		return err
	}
	index, err := loadIndex(manifestPath)
	if err != nil {
		return err
	}

	u := &updater{
		token:    os.Getenv("GITHUB_TOKEN"),
		api:      &http.Client{Timeout: 30 * time.Second},
		download: &http.Client{Timeout: 5 * time.Minute},
	}

	// Entries of plugins no longer in the registry are dropped.
	keep := map[string]bool{}
	for _, e := range reg.Plugins {
		keep[e.PluginID] = true
	}
	kept := index.Plugins[:0]
	for _, pkg := range index.Plugins {
		if keep[pkg.Manifest.GetPluginId()] {
			kept = append(kept, pkg)
		}
	}
	index.Plugins = kept

	var failures []error
	for _, e := range reg.Plugins {
		pkg, err := u.latest(ctx, e, catalog.FindPackage(index, e.PluginID))
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", e.Repository, err))
			continue
		}
		if pkg != nil {
			index = catalog.UpsertPackage(index, *pkg)
		}
	}

	if err := writeIndex(manifestPath, index); err != nil {
		return err
	}
	return errors.Join(failures...)
}

type updater struct {
	token    string
	api      *http.Client
	download *http.Client
}

// latest returns the catalog entry for the repository's latest release, or
// nil when current already lists it or the repository has no release yet.
func (u *updater) latest(ctx context.Context, e registryEntry, current *catalog.CatalogPackage) (*catalog.CatalogPackage, error) {
	var release catalog.Release
	status, err := u.githubJSON(ctx, "https://api.github.com/repos/"+e.Repository+"/releases/latest", &release)
	if status == http.StatusNotFound {
		fmt.Fprintf(os.Stderr, "%s: no release yet, skipped\n", e.Repository)
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("fetch latest release: %w", err)
	}

	tag := release.TagName
	if err := catalog.ValidateInputs(e.Repository, tag); err != nil {
		return nil, err
	}
	version := catalog.VersionFromTag(tag)
	if current != nil && current.Manifest.GetVersion() == version {
		fmt.Fprintf(os.Stderr, "%s: %s already listed\n", e.Repository, tag)
		return nil, nil
	}
	if _, err := catalog.CheckVersion(current, version, false); err != nil {
		return nil, err
	}
	if err := catalog.CheckRelease(tag, release); err != nil {
		return nil, err
	}
	assets, err := catalog.ParseReleaseAssets(e.Repository, release)
	if err != nil {
		return nil, err
	}
	if err := catalog.CheckSignatureRatchet(current, assets.BundleURL); err != nil {
		return nil, err
	}

	digests, commit, err := u.verifyBinaries(ctx, e.Repository, version, assets)
	if err != nil {
		return nil, err
	}
	if commit == "" {
		if commit, err = u.tagCommit(ctx, e.Repository, tag); err != nil {
			return nil, fmt.Errorf("resolve %s: %w", tag, err)
		}
	}

	source, err := u.sourceManifest(ctx, e.Repository, commit)
	if err != nil {
		return nil, err
	}
	if source.GetPluginId() != e.PluginID {
		return nil, fmt.Errorf("release manifest names plugin %q, plugins.json expects %q", source.GetPluginId(), e.PluginID)
	}
	pkg, err := catalog.BuildPackageFromRelease(e.Repository, source, release)
	if err != nil {
		return nil, err
	}
	pkg.Tag, pkg.SourceCommit = tag, commit
	for platform, digest := range digests {
		b := pkg.Binaries[platform]
		b.Checksum = digest
		pkg.Binaries[platform] = b
	}
	fmt.Fprintf(os.Stderr, "%s: listed %s (%s)\n", e.Repository, tag, commit)
	return &pkg, nil
}

func (u *updater) verifyBinaries(ctx context.Context, repo, version string, assets catalog.ReleaseAssets) (map[string]string, string, error) {
	if len(assets.Binaries) == 0 || assets.ChecksumsURL == "" {
		return nil, "", errors.New("release needs plugin binaries and checksums.txt")
	}
	dir, err := os.MkdirTemp("", "silo-catalog-")
	if err != nil {
		return nil, "", err
	}
	defer os.RemoveAll(dir)

	bundlePath := filepath.Join(dir, catalog.BundleAssetName)
	if assets.BundleURL != "" {
		if _, err := u.fetchFile(ctx, assets.BundleURL, bundlePath, maxBundleBytes); err != nil {
			return nil, "", fmt.Errorf("download bundle: %w", err)
		}
	}
	checksumsPath := filepath.Join(dir, "checksums.txt")
	if _, err := u.fetchFile(ctx, assets.ChecksumsURL, checksumsPath, 64<<10); err != nil {
		return nil, "", fmt.Errorf("download checksums.txt: %w", err)
	}
	checksums, err := os.ReadFile(checksumsPath)
	if err != nil {
		return nil, "", err
	}

	digests := map[string]string{}
	var commit string
	for i, platform := range slices.Sorted(maps.Keys(assets.Binaries)) {
		binPath := filepath.Join(dir, fmt.Sprintf("bin-%d", i))
		digest, err := u.fetchFile(ctx, assets.Binaries[platform], binPath, maxBinaryBytes)
		if err != nil {
			return nil, "", fmt.Errorf("download %s: %w", platform, err)
		}
		if err := catalog.CheckReleaseDigest(string(checksums), "plugin-"+strings.ReplaceAll(platform, "/", "-"), digest); err != nil {
			return nil, "", err
		}
		digests[platform] = digest
		if assets.BundleURL == "" {
			continue
		}
		cmd := exec.CommandContext(ctx, "gh", catalog.VerifyArgs(binPath, bundlePath, repo, version)...)
		cmd.Stderr = os.Stderr
		out, err := cmd.Output()
		if err != nil {
			return nil, "", fmt.Errorf("%s: gh attestation verify: %w", platform, err)
		}
		c, err := catalog.CheckVerifyOutput(out)
		if err != nil {
			return nil, "", fmt.Errorf("%s: %w", platform, err)
		}
		if commit != "" && c != commit {
			return nil, "", fmt.Errorf("%s built from %s, other binaries from %s", platform, c, commit)
		}
		commit = c
	}
	return digests, commit, nil
}

func (u *updater) tagCommit(ctx context.Context, repo, tag string) (string, error) {
	type object struct {
		SHA  string `json:"sha"`
		Type string `json:"type"`
	}
	var ref struct {
		Object object `json:"object"`
	}
	if _, err := u.githubJSON(ctx, "https://api.github.com/repos/"+repo+"/git/ref/tags/"+tag, &ref); err != nil {
		return "", err
	}
	obj := ref.Object
	for range 5 {
		if err := catalog.ValidateCommit(obj.SHA); err != nil {
			return "", err
		}
		switch obj.Type {
		case "commit":
			return obj.SHA, nil
		case "tag":
			var annotated struct {
				Object object `json:"object"`
			}
			if _, err := u.githubJSON(ctx, "https://api.github.com/repos/"+repo+"/git/tags/"+obj.SHA, &annotated); err != nil {
				return "", err
			}
			obj = annotated.Object
		default:
			return "", fmt.Errorf("tag points at a %s", obj.Type)
		}
	}
	return "", errors.New("tag nested too deep")
}

func (u *updater) sourceManifest(ctx context.Context, repo, commit string) (*catalog.SourceManifest, error) {
	url := "https://raw.githubusercontent.com/" + repo + "/" + commit + "/manifest.json"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := u.api.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: status %d", url, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	return catalog.DecodeSourceManifest(body)
}

func (u *updater) githubJSON(ctx context.Context, url string, dest any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
	if u.token != "" {
		req.Header.Set("Authorization", "Bearer "+u.token)
	}
	resp, err := u.api.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return resp.StatusCode, fmt.Errorf("GET %s: status %d: %s", url, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return resp.StatusCode, json.NewDecoder(resp.Body).Decode(dest)
}

func (u *updater) fetchFile(ctx context.Context, url, path string, limit int64) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := u.download.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GET %s: status %d", url, resp.StatusCode)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, limit+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	if n > limit {
		return "", fmt.Errorf("GET %s: larger than %d bytes", url, limit)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func loadRegistry(path string) (registry, error) {
	var reg registry
	data, err := os.ReadFile(path)
	if err != nil {
		return reg, err
	}
	if err := json.Unmarshal(data, &reg); err != nil {
		return reg, fmt.Errorf("decode %s: %w", path, err)
	}
	seen := map[string]bool{}
	for _, e := range reg.Plugins {
		if err := catalog.ValidateInputs(e.Repository, "v0.0.0"); err != nil {
			return reg, fmt.Errorf("%s: %w", path, err)
		}
		if strings.TrimSpace(e.PluginID) == "" || seen[e.PluginID] {
			return reg, fmt.Errorf("%s: plugin_id for %s is empty or listed twice", path, e.Repository)
		}
		seen[e.PluginID] = true
	}
	return reg, nil
}

func loadIndex(path string) (catalog.RepositoryIndex, error) {
	var index catalog.RepositoryIndex
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return index, nil
	}
	if err != nil {
		return index, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return index, nil
	}
	if err := json.Unmarshal(data, &index); err != nil {
		return index, fmt.Errorf("decode %s: %w", path, err)
	}
	return index, nil
}

func writeIndex(path string, index catalog.RepositoryIndex) error {
	if index.Plugins == nil {
		index.Plugins = []catalog.CatalogPackage{}
	}
	data, err := json.MarshalIndent(index, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
