// bundle-puller fetches Weftplane agent artifact layers by digest into a
// bundle directory. It is the custom-agent adapter's init-container image:
//
//	bundle-puller --manifest /cfg/pull.json --dest /bundle
//
// pull.json is an array of {repository, digest, dest}. The registry host in
// each repository is replaced by WFP_PULL_REGISTRY (default: the in-cluster
// OCI backend), so a repository written for the external ingress host still
// resolves inside the cluster.
//
// Every manifest and blob is verified against its sha256 digest; the content
// is untrusted even when the transport is plain HTTP, because the pin is the
// trust anchor (operator design §5.1 rule 1).
package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

type pullEntry struct {
	Repository string `json:"repository"`
	Digest     string `json:"digest"`
	Dest       string `json:"dest"`
}

type layer struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
}

// indexEntry is one platform manifest inside an image index.
type indexEntry struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Platform  struct {
		Architecture string `json:"architecture"`
		OS           string `json:"os"`
	} `json:"platform"`
}

type manifest struct {
	MediaType string `json:"mediaType"`
	Config    struct {
		Digest string `json:"digest"`
		Size   int64  `json:"size"`
	} `json:"config"`
	Layers []layer `json:"layers"`
	// Index/manifest-list fields; a multi-arch index is resolved to the
	// build platform's architecture.
	Manifests []indexEntry `json:"manifests"`
}

const (
	manifestAccept = "application/vnd.oci.image.manifest.v1+json, " +
		"application/vnd.docker.distribution.manifest.v2+json, " +
		"application/vnd.oci.image.index.v1+json, " +
		"application/vnd.docker.distribution.manifest.list.v2+json"

	// maxManifestBytes bounds the manifest/index document.
	maxManifestBytes = 4 << 20
	// maxConfigBytes bounds the image config blob.
	maxConfigBytes = 4 << 20
	// maxLayerBytes bounds one compressed layer download.
	maxLayerBytes = 256 << 20
	// maxExtractedBytes bounds the uncompressed output of one layer
	// (decompression-bomb guard).
	maxExtractedBytes = 512 << 20
	// maxEntryBytes bounds one tar member (a single bundle file).
	maxEntryBytes = 64 << 20
)

func main() {
	manifestPath := flag.String("manifest", "/cfg/pull.json", "path to the pull manifest")
	destRoot := flag.String("dest", "/bundle", "bundle destination root")
	flag.Parse()

	raw, err := os.ReadFile(*manifestPath)
	if err != nil {
		log.Fatalf("read pull manifest: %v", err)
	}
	var entries []pullEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		log.Fatalf("parse pull manifest: %v", err)
	}

	registry := os.Getenv("WFP_PULL_REGISTRY")
	if registry == "" {
		registry = "weftplane-oci.weftplane-system.svc:5000"
	}
	scheme := os.Getenv("WFP_PULL_SCHEME")
	if scheme == "" {
		scheme = "http"
	}

	client := &http.Client{
		Timeout: 120 * time.Second,
		// The registry is in-cluster and trusted to serve blobs, not to
		// redirect the puller at arbitrary hosts.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("too many redirects")
			}
			if req.URL.Host != via[0].URL.Host {
				return fmt.Errorf("cross-host redirect %s -> %s refused", via[0].URL.Host, req.URL.Host)
			}
			return nil
		},
	}
	for _, e := range entries {
		if err := pullOne(client, scheme, registry, e, *destRoot); err != nil {
			log.Fatalf("pull %s@%s: %v", e.Repository, e.Digest, err)
		}
	}
	log.Printf("bundle-puller: %d artifact(s) fetched into %s", len(entries), *destRoot)
}

func pullOne(client *http.Client, scheme, registry string, e pullEntry, destRoot string) error {
	_, repoPath, ok := strings.Cut(e.Repository, "/")
	if !ok || repoPath == "" {
		return fmt.Errorf("repository %q must be <host>/<path>", e.Repository)
	}
	// The repository is caller-supplied config, but the path must still be
	// a plain registry path: dot segments would traverse the /v2/ API.
	for _, seg := range strings.Split(repoPath, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("repository %q has an invalid path segment %q", e.Repository, seg)
		}
	}
	if err := checkDigest(e.Digest); err != nil {
		return fmt.Errorf("entry digest: %w", err)
	}
	base := scheme + "://" + registry + "/v2/" + repoPath

	body, err := fetchBytes(client, base+"/manifests/"+e.Digest, manifestAccept, maxManifestBytes)
	if err != nil {
		return err
	}
	if err := verifyDigest(e.Digest, body); err != nil {
		return fmt.Errorf("manifest: %w", err)
	}
	var mf manifest
	if err := json.Unmarshal(body, &mf); err != nil {
		return fmt.Errorf("parse manifest: %w", err)
	}
	if len(mf.Manifests) > 0 {
		digest := ""
		for _, sub := range mf.Manifests {
			if sub.Platform.Architecture == buildArch() && (sub.Platform.OS == "" || sub.Platform.OS == "linux") {
				digest = sub.Digest
				break
			}
		}
		if digest == "" {
			return fmt.Errorf("multi-arch manifest has no linux/%s entry", buildArch())
		}
		body, err = fetchBytes(client, base+"/manifests/"+digest, manifestAccept, maxManifestBytes)
		if err != nil {
			return err
		}
		if err := verifyDigest(digest, body); err != nil {
			return fmt.Errorf("platform manifest: %w", err)
		}
		if err := json.Unmarshal(body, &mf); err != nil {
			return fmt.Errorf("parse platform manifest: %w", err)
		}
	}

	destDir, err := safeJoin(destRoot, e.Dest)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(destDir, "manifest.json"), body, 0o644); err != nil {
		return err
	}
	if mf.Config.Digest != "" {
		if err := checkDigest(mf.Config.Digest); err != nil {
			return fmt.Errorf("config digest: %w", err)
		}
		if mf.Config.Size > maxConfigBytes {
			return fmt.Errorf("config blob size %d exceeds cap %d", mf.Config.Size, maxConfigBytes)
		}
		cfg, err := fetchBytes(client, base+"/blobs/"+mf.Config.Digest, "", maxConfigBytes)
		if err != nil {
			return err
		}
		if err := verifyDigest(mf.Config.Digest, cfg); err != nil {
			return fmt.Errorf("config blob: %w", err)
		}
		if err := os.WriteFile(filepath.Join(destDir, "config.json"), cfg, 0o644); err != nil {
			return err
		}
	}

	tmpDir, err := os.MkdirTemp(destRoot, ".pull-")
	if err != nil {
		return fmt.Errorf("temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	for _, l := range mf.Layers {
		if err := checkDigest(l.Digest); err != nil {
			return fmt.Errorf("layer digest: %w", err)
		}
		if l.Size > maxLayerBytes {
			return fmt.Errorf("layer %s size %d exceeds cap %d", l.Digest, l.Size, maxLayerBytes)
		}
		blobPath, err := fetchBlob(client, base+"/blobs/"+l.Digest, l.Digest, maxLayerBytes, tmpDir)
		if err != nil {
			return fmt.Errorf("layer %s: %w", l.Digest, err)
		}
		if err := extractLayer(destDir, l, blobPath); err != nil {
			os.Remove(blobPath)
			return fmt.Errorf("layer %s: %w", l.Digest, err)
		}
		os.Remove(blobPath)
	}
	return nil
}

// checkDigest accepts only a sha256 pin of the canonical 64-hex form.
func checkDigest(d string) error {
	if !strings.HasPrefix(d, "sha256:") || len(d) != len("sha256:")+64 {
		return fmt.Errorf("%q is not a sha256:<64 hex> pin", d)
	}
	if _, err := hex.DecodeString(d[len("sha256:"):]); err != nil {
		return fmt.Errorf("%q has a non-hex digest", d)
	}
	return nil
}

// verifyDigest checks content against its sha256 pin.
func verifyDigest(want string, data []byte) error {
	sum := sha256.Sum256(data)
	if got := "sha256:" + hex.EncodeToString(sum[:]); got != want {
		return fmt.Errorf("digest mismatch: want %s, got %s", want, got)
	}
	return nil
}

// fetchBytes GETs a small document (manifest, config) with a hard cap.
func fetchBytes(client *http.Client, url, accept string, max int64) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("GET %s: body exceeds %d bytes", url, max)
	}
	return data, nil
}

// fetchBlob streams a layer to a temp file, hashing as it goes, and verifies
// the pin before returning the path. Streaming keeps a large layer out of
// the puller's memory.
func fetchBlob(client *http.Client, url, want string, max int64, dir string) (string, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	f, err := os.CreateTemp(dir, "blob-")
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, max+1))
	closeErr := f.Close()
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	if closeErr != nil {
		os.Remove(f.Name())
		return "", closeErr
	}
	if n > max {
		os.Remove(f.Name())
		return "", fmt.Errorf("GET %s: body exceeds %d bytes", url, max)
	}
	got := "sha256:" + hex.EncodeToString(h.Sum(nil))
	if got != want {
		os.Remove(f.Name())
		return "", fmt.Errorf("digest mismatch: want %s, got %s", want, got)
	}
	return f.Name(), nil
}

// extractLayer writes one layer's content into destDir: gzip and tar are
// unwrapped; a raw (instructions/markdown) layer is written as
// instructions.md; anything else is kept as <digest>.blob.
func extractLayer(destDir string, l layer, blobPath string) error {
	f, err := os.Open(blobPath)
	if err != nil {
		return err
	}
	defer f.Close()

	head := make([]byte, 512)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return err
	}
	head = head[:n]
	stream := io.MultiReader(bytes.NewReader(head), f)

	var r io.Reader = stream
	if len(head) > 2 && head[0] == 0x1f && head[1] == 0x8b {
		gz, err := gzip.NewReader(stream)
		if err != nil {
			return err
		}
		defer gz.Close()
		r = gz
		head, err = readHead(r)
		if err != nil {
			return err
		}
		stream = io.MultiReader(bytes.NewReader(head), gz)
		r = stream
	}

	if len(head) > 262 && string(head[257:262]) == "ustar" {
		return extractTar(destDir, r)
	}

	name := "instructions.md"
	if !strings.Contains(l.MediaType, "instructions") && !strings.Contains(l.MediaType, "markdown") {
		name = strings.TrimPrefix(l.Digest, "sha256:") + ".blob"
	}
	target, err := safeJoin(destDir, name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer out.Close()
	written, err := io.Copy(out, io.LimitReader(r, maxExtractedBytes+1))
	if err != nil {
		return err
	}
	if written > maxExtractedBytes {
		return fmt.Errorf("layer expands beyond %d bytes", maxExtractedBytes)
	}
	return nil
}

// readHead reads up to 512 bytes from r, tolerating short reads at EOF.
func readHead(r io.Reader) ([]byte, error) {
	buf := make([]byte, 512)
	n, err := io.ReadFull(r, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	return buf[:n], nil
}

// extractTar unpacks a tar stream under destDir. Absolute paths and ".."
// escapes are refused; symlinks, hardlinks and device nodes are refused
// outright (a bundle is plain files, and a link would let a later entry
// write through it).
func extractTar(destDir string, r io.Reader) error {
	tr := tar.NewReader(r)
	var total int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		target, err := safeJoin(destDir, hdr.Name)
		if err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if hdr.Size < 0 || hdr.Size > maxEntryBytes {
				return fmt.Errorf("entry %q size %d exceeds cap %d", hdr.Name, hdr.Size, maxEntryBytes)
			}
			if total+hdr.Size > maxExtractedBytes {
				return fmt.Errorf("layer expands beyond %d bytes", maxExtractedBytes)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			n, err := io.Copy(f, tr)
			closeErr := f.Close()
			if err != nil {
				return err
			}
			if closeErr != nil {
				return closeErr
			}
			total += n
			if total > maxExtractedBytes {
				return fmt.Errorf("layer expands beyond %d bytes", maxExtractedBytes)
			}
		default:
			return fmt.Errorf("entry %q has unsupported type %q", hdr.Name, hdr.Typeflag)
		}
	}
}

// safeJoin resolves name under root and refuses escapes (absolute paths and
// ".." segments) — layer names come from a registry and are untrusted.
func safeJoin(root, name string) (string, error) {
	if name == "" {
		return "", fmt.Errorf("empty path")
	}
	clean := path.Clean("/" + name)
	root = filepath.Clean(root)
	p := filepath.Join(root, filepath.FromSlash(clean))
	if p != root && !strings.HasPrefix(p, root+string(os.PathSeparator)) {
		return "", fmt.Errorf("path %q escapes %q", name, root)
	}
	return p, nil
}

// buildArch is the architecture the puller runs on; a multi-arch index
// resolves to it so the bundle matches the runtime that reads it.
func buildArch() string {
	switch runtime.GOARCH {
	case "arm64", "amd64":
		return runtime.GOARCH
	default:
		return "amd64"
	}
}
