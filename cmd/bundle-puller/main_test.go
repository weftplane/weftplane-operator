package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func digestOf(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestCheckDigest(t *testing.T) {
	good := digestOf([]byte("x"))
	if err := checkDigest(good); err != nil {
		t.Fatalf("valid pin refused: %v", err)
	}
	for _, bad := range []string{
		"", "sha256:", "sha256:abc", "md5:" + strings.Repeat("a", 64),
		"sha256:" + strings.Repeat("z", 64), good + "0",
	} {
		if err := checkDigest(bad); err == nil {
			t.Errorf("digest %q accepted", bad)
		}
	}
}

func TestVerifyDigestMismatch(t *testing.T) {
	if err := verifyDigest(digestOf([]byte("a")), []byte("b")); err == nil {
		t.Fatal("mismatched content accepted")
	}
}

func TestSafeJoinContainsEveryName(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"../etc/passwd", "../../x", "/abs", "a/../../b", "sub/dir/file"} {
		p, err := safeJoin(root, name)
		if err != nil {
			t.Errorf("%q refused: %v", name, err)
			continue
		}
		// The invariant is containment: absolute names and ".." segments
		// are normalized under root, never resolved against the filesystem.
		if p != root && !strings.HasPrefix(p, root+string(os.PathSeparator)) {
			t.Errorf("%q joined outside root: %q", name, p)
		}
	}
	if _, err := safeJoin(root, ""); err == nil {
		t.Error("empty path accepted")
	}
	p, err := safeJoin(root, "sub/dir/file")
	if err != nil || p != filepath.Join(root, "sub/dir/file") {
		t.Fatalf("nested join = %q, %v", p, err)
	}
}

func tarBytes(t *testing.T, entries ...struct {
	name string
	body []byte
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		if err := tw.WriteHeader(&tar.Header{
			Name: e.name, Mode: 0o644, Size: int64(len(e.body)), Typeflag: tar.TypeReg,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExtractTarRefusesSymlinksAndEscapes(t *testing.T) {
	dir := t.TempDir()

	var link bytes.Buffer
	tw := tar.NewWriter(&link)
	_ = tw.WriteHeader(&tar.Header{Name: "evil", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})
	_ = tw.Close()
	if err := extractTar(dir, bytes.NewReader(link.Bytes())); err == nil {
		t.Fatal("symlink entry accepted")
	}

	var esc bytes.Buffer
	tw = tar.NewWriter(&esc)
	_ = tw.WriteHeader(&tar.Header{Name: "../escape", Typeflag: tar.TypeReg, Size: 1})
	_, _ = tw.Write([]byte("x"))
	_ = tw.Close()
	if err := extractTar(dir, bytes.NewReader(esc.Bytes())); err != nil {
		t.Fatalf("contained entry refused: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "escape")); err != nil {
		t.Errorf("entry not written under root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "..", "escape")); err == nil {
		t.Error("entry written outside root")
	}
}

func TestExtractLayerGzipTar(t *testing.T) {
	dir := t.TempDir()
	inner := tarBytes(t, struct {
		name string
		body []byte
	}{"agent/system.md", []byte("# system")})
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write(inner)
	_ = zw.Close()

	blob := filepath.Join(dir, "blob")
	if err := os.WriteFile(blob, gz.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "out")
	l := layer{MediaType: "application/vnd.oci.image.layer.v1.tar+gzip", Digest: digestOf(gz.Bytes())}
	if err := extractLayer(dest, l, blob); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dest, "agent/system.md"))
	if err != nil || string(got) != "# system" {
		t.Fatalf("extracted = %q, %v", got, err)
	}
}

func TestExtractLayerRawInstructions(t *testing.T) {
	dir := t.TempDir()
	body := []byte("# do the thing")
	blob := filepath.Join(dir, "blob")
	if err := os.WriteFile(blob, body, 0o644); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "out")
	l := layer{MediaType: "application/vnd.weftplane.instructions.v1+md", Digest: digestOf(body)}
	if err := extractLayer(dest, l, blob); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dest, "instructions.md"))
	if err != nil || string(got) != string(body) {
		t.Fatalf("instructions = %q, %v", got, err)
	}
}

// registry serves manifests and blobs by digest for one repo path.
func registry(t *testing.T, repoPath string, docs map[string][]byte) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := "/v2/" + repoPath + "/manifests/"
		if strings.HasPrefix(r.URL.Path, want) {
			if b, ok := docs[strings.TrimPrefix(r.URL.Path, want)]; ok {
				_, _ = w.Write(b)
				return
			}
		}
		want = "/v2/" + repoPath + "/blobs/"
		if strings.HasPrefix(r.URL.Path, want) {
			if b, ok := docs[strings.TrimPrefix(r.URL.Path, want)]; ok {
				_, _ = w.Write(b)
				return
			}
		}
		http.NotFound(w, r)
	}))
}

func TestPullOneVerifiesAndExtracts(t *testing.T) {
	repoPath := "acme/agents/sre"
	layerBody := tarBytes(t, struct {
		name string
		body []byte
	}{"agent/system.md", []byte("# system")})
	layerDigest := digestOf(layerBody)
	cfgBody := []byte(`{"architecture":"amd64","os":"linux"}`)
	cfgDigest := digestOf(cfgBody)
	mf := manifest{MediaType: "application/vnd.oci.image.manifest.v1+json"}
	mf.Config.Digest = cfgDigest
	mf.Config.Size = int64(len(cfgBody))
	mf.Layers = []layer{{MediaType: "application/vnd.oci.image.layer.v1.tar", Digest: layerDigest, Size: int64(len(layerBody))}}
	mfBody, _ := json.Marshal(mf)
	mfDigest := digestOf(mfBody)

	srv := registry(t, repoPath, map[string][]byte{
		mfDigest:    mfBody,
		cfgDigest:   cfgBody,
		layerDigest: layerBody,
	})
	defer srv.Close()

	destRoot := t.TempDir()
	entry := pullEntry{Repository: "ghcr.io/" + repoPath, Digest: mfDigest, Dest: "bundle"}
	client := &http.Client{Timeout: 5 * time.Second}
	if err := pullOne(client, "http", strings.TrimPrefix(srv.URL, "http://"), entry, destRoot); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(destRoot, "bundle", "agent/system.md")); err != nil || string(got) != "# system" {
		t.Fatalf("bundle file = %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(destRoot, "bundle", "config.json")); err != nil || string(got) != string(cfgBody) {
		t.Fatalf("config = %q, %v", got, err)
	}
}

func TestPullOneRejectsDotSegments(t *testing.T) {
	entry := pullEntry{Repository: "ghcr.io/acme/../etc", Digest: digestOf([]byte("m")), Dest: "bundle"}
	client := &http.Client{Timeout: time.Second}
	err := pullOne(client, "http", "127.0.0.1:1", entry, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "invalid path segment") {
		t.Fatalf("dot segment err = %v", err)
	}
}

func TestPullOneRejectsCorruptLayer(t *testing.T) {
	repoPath := "acme/agents/sre"
	layerBody := []byte("not the pinned bytes")
	layerDigest := digestOf([]byte("the pinned bytes"))
	cfgBody := []byte(`{}`)
	cfgDigest := digestOf(cfgBody)
	mf := manifest{}
	mf.Config.Digest = cfgDigest
	mf.Layers = []layer{{Digest: layerDigest, Size: int64(len(layerBody))}}
	mfBody, _ := json.Marshal(mf)
	mfDigest := digestOf(mfBody)

	srv := registry(t, repoPath, map[string][]byte{
		mfDigest:    mfBody,
		cfgDigest:   cfgBody,
		layerDigest: layerBody,
	})
	defer srv.Close()

	destRoot := t.TempDir()
	entry := pullEntry{Repository: "ghcr.io/" + repoPath, Digest: mfDigest, Dest: "bundle"}
	client := &http.Client{Timeout: 5 * time.Second}
	err := pullOne(client, "http", strings.TrimPrefix(srv.URL, "http://"), entry, destRoot)
	if err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("corrupt layer err = %v, want digest mismatch", err)
	}
}

func TestPullOneResolvesMultiArchIndex(t *testing.T) {
	repoPath := "acme/agents/sre"
	inner := manifest{}
	innerBody, _ := json.Marshal(inner)
	innerDigest := digestOf(innerBody)

	sub := indexEntry{MediaType: "application/vnd.oci.image.manifest.v1+json", Digest: innerDigest}
	sub.Platform.Architecture = buildArch()
	sub.Platform.OS = "linux"
	idx := manifest{Manifests: []indexEntry{sub}}
	idxBody, _ := json.Marshal(idx)
	idxDigest := digestOf(idxBody)

	srv := registry(t, repoPath, map[string][]byte{idxDigest: idxBody, innerDigest: innerBody})
	defer srv.Close()

	destRoot := t.TempDir()
	entry := pullEntry{Repository: "ghcr.io/" + repoPath, Digest: idxDigest, Dest: "bundle"}
	client := &http.Client{Timeout: 5 * time.Second}
	if err := pullOne(client, "http", strings.TrimPrefix(srv.URL, "http://"), entry, destRoot); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(destRoot, "bundle", "manifest.json"))
	if err != nil || !bytes.Equal(got, innerBody) {
		t.Fatalf("manifest.json = %s, %v", got, err)
	}
}

func TestSafeJoinContainsParentTraversal(t *testing.T) {
	root := t.TempDir()
	p, err := safeJoin(root, "../outside")
	if err != nil {
		return // refusing is also acceptable
	}
	if !strings.HasPrefix(p, root+string(os.PathSeparator)) && p != root {
		t.Fatalf("dest escaped root: %q", p)
	}
}

func TestExtractLayerPlainTar(t *testing.T) {
	dir := t.TempDir()
	body := tarBytes(t, struct {
		name string
		body []byte
	}{"a.txt", []byte("hello")})
	blob := filepath.Join(dir, "blob")
	if err := os.WriteFile(blob, body, 0o644); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "out")
	l := layer{MediaType: "application/vnd.oci.image.layer.v1.tar", Digest: digestOf(body)}
	if err := extractLayer(dest, l, blob); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dest, "a.txt")); err != nil || string(got) != "hello" {
		t.Fatalf("a.txt = %q, %v", got, err)
	}
}
