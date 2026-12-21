package integration_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/konflux-ci/gobsi/internal/oci"
	"github.com/konflux-ci/gobsi/pkg/gobsi"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// buildTestSRPM builds a default "testpkg" SRPM and returns its path.
func buildTestSRPM(t *testing.T) string {
	return buildTestSRPMNamed(t, "testpkg", "1.0")
}

// buildTestSRPMNamed builds an SRPM for the given package name and version and
// returns its path. Distinct names/versions yield distinct SRPMs (and thus
// distinct inner artifact hashes), which the merge tests rely on.
func buildTestSRPMNamed(t *testing.T, name, version string) string {
	t.Helper()

	for _, tool := range []string{"rpmbuild", "tar"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available, skipping integration test", tool)
		}
	}

	topDir := t.TempDir()
	for _, sub := range []string{"SOURCES", "SPECS", "SRPMS", "BUILD", "RPMS"} {
		os.MkdirAll(filepath.Join(topDir, sub), 0o755)
	}

	srcName := fmt.Sprintf("%s-%s", name, version)
	srcDir := filepath.Join(topDir, "SOURCES", srcName)
	os.MkdirAll(srcDir, 0o755)
	os.WriteFile(filepath.Join(srcDir, "README"), []byte("test"), 0o644)

	tarCmd := exec.Command("tar", "czf",
		filepath.Join(topDir, "SOURCES", srcName+".tar.gz"),
		"-C", filepath.Join(topDir, "SOURCES"),
		srcName,
	)
	if out, err := tarCmd.CombinedOutput(); err != nil {
		t.Fatalf("creating source tarball: %v\n%s", err, out)
	}

	spec := fmt.Sprintf(`Name: %s
Version: %s
Release: 1
Summary: Test package
License: MIT
Source0: %s.tar.gz

%%description
Test
`, name, version, srcName)
	specPath := filepath.Join(topDir, "SPECS", name+".spec")
	os.WriteFile(specPath, []byte(spec), 0o644)

	rpmbuild := exec.Command("rpmbuild",
		"--define", fmt.Sprintf("_topdir %s", topDir),
		"-bs", specPath,
	)
	if out, err := rpmbuild.CombinedOutput(); err != nil {
		t.Fatalf("rpmbuild failed: %v\n%s", err, out)
	}

	matches, err := filepath.Glob(filepath.Join(topDir, "SRPMS", "*.src.rpm"))
	if err != nil {
		t.Fatalf("globbing SRPMS: %v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("expected rpmbuild to produce 1 SRPM, got %d", len(matches))
	}

	return matches[0]
}

func TestEndToEnd(t *testing.T) {
	srpmDir := filepath.Dir(buildTestSRPM(t))

	extraDir := t.TempDir()
	os.WriteFile(filepath.Join(extraDir, "extra-file.txt"), []byte("extra content"), 0o644)

	outputDir := t.TempDir()

	err := gobsi.BuildSourceImage(gobsi.BuildConfig{
		SRPMDir:   srpmDir,
		ExtraDirs: []string{extraDir},
		OutputDir: outputDir,
	})
	if err != nil {
		t.Fatalf("BuildSourceImage: %v", err)
	}

	// Validate oci-layout
	layoutData, err := os.ReadFile(filepath.Join(outputDir, "oci-layout"))
	if err != nil {
		t.Fatalf("reading oci-layout: %v", err)
	}
	var layout ocispec.ImageLayout
	if err := json.Unmarshal(layoutData, &layout); err != nil {
		t.Fatalf("parsing oci-layout: %v", err)
	}
	if layout.Version != ocispec.ImageLayoutVersion {
		t.Errorf("oci-layout version: expected %s, got %s", ocispec.ImageLayoutVersion, layout.Version)
	}

	// Validate index.json
	indexData, err := os.ReadFile(filepath.Join(outputDir, "index.json"))
	if err != nil {
		t.Fatalf("reading index.json: %v", err)
	}
	var index ocispec.Index
	if err := json.Unmarshal(indexData, &index); err != nil {
		t.Fatalf("parsing index.json: %v", err)
	}
	if len(index.Manifests) != 1 {
		t.Fatalf("expected 1 manifest in index, got %d", len(index.Manifests))
	}

	// Validate manifest blob
	manifestDesc := index.Manifests[0]
	manifestBlobPath := filepath.Join(outputDir, "blobs", "sha256", manifestDesc.Digest.Encoded())
	manifestBlobData, err := os.ReadFile(manifestBlobPath)
	if err != nil {
		t.Fatalf("reading manifest blob: %v", err)
	}
	var savedManifest ocispec.Manifest
	if err := json.Unmarshal(manifestBlobData, &savedManifest); err != nil {
		t.Fatalf("parsing manifest: %v", err)
	}

	expectedLayers := 2
	if len(savedManifest.Layers) != expectedLayers {
		t.Errorf("expected %d layers, got %d", expectedLayers, len(savedManifest.Layers))
	}

	// Validate config blob
	configBlobPath := filepath.Join(outputDir, "blobs", "sha256", savedManifest.Config.Digest.Encoded())
	configBlobData, err := os.ReadFile(configBlobPath)
	if err != nil {
		t.Fatalf("reading config blob: %v", err)
	}
	var savedConfig ocispec.Image
	if err := json.Unmarshal(configBlobData, &savedConfig); err != nil {
		t.Fatalf("parsing config: %v", err)
	}
	if len(savedConfig.RootFS.DiffIDs) != expectedLayers {
		t.Errorf("expected %d diffIDs, got %d", expectedLayers, len(savedConfig.RootFS.DiffIDs))
	}

	// Validate layer blobs exist and have expected annotations
	for i, layerDesc := range savedManifest.Layers {
		blobPath := filepath.Join(outputDir, "blobs", "sha256", layerDesc.Digest.Encoded())
		if _, err := os.Stat(blobPath); err != nil {
			t.Errorf("layer %d blob missing: %v", i, err)
			continue
		}

		if _, ok := layerDesc.Annotations["source.artifact.filename.checksum"]; !ok {
			t.Errorf("layer %d missing source.artifact.filename.checksum annotation", i)
		}

		if layerDesc.MediaType != ocispec.MediaTypeImageLayerGzip {
			t.Errorf("layer %d mediaType: expected %s, got %s", i, ocispec.MediaTypeImageLayerGzip, layerDesc.MediaType)
		}
	}

	// Validate SRPM layer annotations
	srpmLayer := savedManifest.Layers[0]
	for _, key := range []string{
		"source.artifact.filename",
		"source.artifact.name",
		"source.artifact.version",
		"source.artifact.release",
		"source.artifact.license",
	} {
		if v, ok := srpmLayer.Annotations[key]; !ok || v == "" {
			t.Errorf("SRPM layer missing annotation %s", key)
		}
	}
	if srpmLayer.Annotations["source.artifact.name"] != "testpkg" {
		t.Errorf("SRPM name: expected testpkg, got %s", srpmLayer.Annotations["source.artifact.name"])
	}
	if srpmLayer.Annotations["source.artifact.version"] != "1.0" {
		t.Errorf("SRPM version: expected 1.0, got %s", srpmLayer.Annotations["source.artifact.version"])
	}

	// Validate extra source layer annotations
	extraLayer := savedManifest.Layers[1]
	extraName := extraLayer.Annotations["source.artifact.name"]
	if !strings.HasPrefix(extraName, "extra-src-") || !strings.HasSuffix(extraName, ".tar") {
		t.Errorf("extra source name: expected extra-src-<checksum>.tar, got %s", extraName)
	}
	if extraLayer.Annotations["source.artifact.mimetype"] != "application/x-tar" {
		t.Errorf("extra source mimetype: expected application/x-tar, got %s", extraLayer.Annotations["source.artifact.mimetype"])
	}

	// Validate layer tar internal structure has blob + symlink
	for i, layerDesc := range savedManifest.Layers {
		blobPath := filepath.Join(outputDir, "blobs", "sha256", layerDesc.Digest.Encoded())
		blobData, err := os.ReadFile(blobPath)
		if err != nil {
			continue
		}

		layerData := uncompressedLayer(t, blobData)
		tarReader := tar.NewReader(bytes.NewReader(layerData))
		hasBlob := false
		hasSymlink := false
		for {
			header, err := tarReader.Next()
			if err != nil {
				break
			}
			if strings.HasPrefix(header.Name, "./blobs/sha256/") && header.Typeflag == tar.TypeReg {
				hasBlob = true
			}
			if header.Typeflag == tar.TypeSymlink {
				hasSymlink = true
			}
		}
		if !hasBlob {
			t.Errorf("layer %d tar missing blob entry", i)
		}
		if !hasSymlink {
			t.Errorf("layer %d tar missing symlink entry", i)
		}
	}
}

// readManifest reads the single image manifest of the OCI layout at dir.
func readManifest(t *testing.T, dir string) ocispec.Manifest {
	t.Helper()
	indexData, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatalf("reading index.json: %v", err)
	}
	var index ocispec.Index
	if err := json.Unmarshal(indexData, &index); err != nil {
		t.Fatalf("parsing index.json: %v", err)
	}
	if len(index.Manifests) != 1 {
		t.Fatalf("expected 1 manifest, got %d", len(index.Manifests))
	}
	blob, err := os.ReadFile(filepath.Join(dir, "blobs", "sha256", index.Manifests[0].Digest.Encoded()))
	if err != nil {
		t.Fatalf("reading manifest blob: %v", err)
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(blob, &m); err != nil {
		t.Fatalf("parsing manifest: %v", err)
	}
	return m
}

// assertSRPMLayer checks that l packs the SRPM at srpmPath and that its
// annotations describe that package.
func assertSRPMLayer(t *testing.T, what string, l oci.MergeLayer, srpmPath, name string) {
	t.Helper()
	want, err := os.ReadFile(srpmPath)
	if err != nil {
		t.Fatalf("reading SRPM %s: %v", srpmPath, err)
	}
	if !bytes.Equal(layerArtifact(t, l), want) {
		t.Errorf("%s does not pack SRPM %s", what, name)
	}

	ann := l.Descriptor.Annotations
	if got := ann["source.artifact.name"]; got != name {
		t.Errorf("%s name: got %q, want %q", what, got, name)
	}
	if got, w := ann["source.artifact.filename.checksum"], "sha256:"+sha256Hex(want); got != w {
		t.Errorf("%s checksum: got %q, want %q", what, got, w)
	}
}

// assertExtraSourceLayer checks that l packs an extra-source tar containing
// file with the given contents, and that its annotations describe that tar.
func assertExtraSourceLayer(t *testing.T, what string, l oci.MergeLayer, file, contents string) {
	t.Helper()
	tarData := layerArtifact(t, l)
	if got, ok := tarEntry(t, bytes.NewReader(tarData), file); !ok {
		t.Errorf("%s artifact does not contain %s", what, file)
	} else if string(got) != contents {
		t.Errorf("%s %s: got %q, want %q", what, file, got, contents)
	}

	ann := l.Descriptor.Annotations
	if got, w := ann["source.artifact.name"], "extra-src-"+sha256Hex(tarData)+".tar"; got != w {
		t.Errorf("%s name: got %q, want %q", what, got, w)
	}
	if got, w := ann["source.artifact.filename.checksum"], "sha256:"+sha256Hex(tarData); got != w {
		t.Errorf("%s checksum: got %q, want %q", what, got, w)
	}
	if got := ann["source.artifact.mimetype"]; got != "application/x-tar" {
		t.Errorf("%s mimetype: got %q, want %q", what, got, "application/x-tar")
	}
}

// loadImage loads the OCI layout at dir.
func loadImage(t *testing.T, dir string) *oci.LoadedImage {
	t.Helper()
	img, err := oci.LoadImage(dir)
	if err != nil {
		t.Fatalf("loading image %s: %v", dir, err)
	}
	return img
}

// tarEntry returns the contents of the first regular file in the tar read from
// r whose name starts with prefix.
func tarEntry(t *testing.T, r io.Reader, prefix string) ([]byte, bool) {
	t.Helper()
	tarReader := tar.NewReader(r)
	for {
		hdr, err := tarReader.Next()
		if err == io.EOF {
			return nil, false
		}
		if err != nil {
			t.Fatalf("reading tar: %v", err)
		}
		if hdr.Typeflag != tar.TypeReg || !strings.HasPrefix(hdr.Name, prefix) {
			continue
		}
		data, err := io.ReadAll(tarReader)
		if err != nil {
			t.Fatalf("reading tar entry %s: %v", hdr.Name, err)
		}
		return data, true
	}
}

// sha256Hex returns the hex sha256 of b, the form gobsi uses in artifact
// names and checksum annotations.
func sha256Hex(b []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

// uncompressedLayer returns the layer tar, decompressing gzip blobs when
// present. Compression is detected from the content, as merging does, not from
// the descriptor's media type.
func uncompressedLayer(t *testing.T, blob []byte) []byte {
	t.Helper()
	layer, err := oci.UncompressedLayer(bytes.NewReader(blob))
	if err != nil {
		t.Fatalf("opening layer: %v", err)
	}
	data, err := io.ReadAll(layer)
	if err != nil {
		t.Fatalf("decompressing layer: %v", err)
	}
	return data
}

// layerArtifact returns the artifact packed at ./blobs/sha256/<hash> inside a
// layer of a built image, decompressing the layer if it is gzipped.
func layerArtifact(t *testing.T, l oci.MergeLayer) []byte {
	t.Helper()
	blob, err := os.ReadFile(l.BlobPath)
	if err != nil {
		t.Fatalf("reading layer blob %s: %v", l.Descriptor.Digest, err)
	}

	data, ok := tarEntry(
		t, bytes.NewReader(uncompressedLayer(t, blob)), "./blobs/sha256/")
	if !ok {
		t.Fatalf("layer %s has no inner artifact entry", l.Descriptor.Digest)
	}
	return data
}

// TestMergeDeduplicatesSRPM verifies a merge where both sides contribute: the
// SRPM shared between the fresh build and the parent collapses to one layer,
// while the fresh-only extra source and the parent-only SRPM both survive.
func TestMergeDeduplicatesSRPM(t *testing.T) {
	shared := buildTestSRPMNamed(t, "pkg-shared", "1.0")
	parentOnly := buildTestSRPMNamed(t, "pkg-parent-only", "2.0")

	// Parent image: the shared SRPM plus one the fresh build does not have.
	parentSrpms := t.TempDir()
	copyFile(t, shared, filepath.Join(parentSrpms, "shared.src.rpm"))
	copyFile(t, parentOnly, filepath.Join(parentSrpms, "parent-only.src.rpm"))
	parent := t.TempDir()
	if err := gobsi.BuildSourceImage(gobsi.BuildConfig{SRPMDir: parentSrpms, OutputDir: parent}); err != nil {
		t.Fatalf("building parent: %v", err)
	}
	if got := len(readManifest(t, parent).Layers); got != 2 {
		t.Fatalf("expected parent to have 2 layers, got %d", got)
	}

	// Fresh build: the shared SRPM plus an extra source, merging the parent.
	extraDir := t.TempDir()
	os.WriteFile(filepath.Join(extraDir, "extra-file.txt"), []byte("extra content"), 0o644)

	out := t.TempDir()
	err := gobsi.BuildSourceImage(gobsi.BuildConfig{
		SRPMDir:   filepath.Dir(shared),
		ExtraDirs: []string{extraDir},
		MergeDirs: []string{parent},
		OutputDir: out,
	})
	if err != nil {
		t.Fatalf("building merged image: %v", err)
	}

	outImg := loadImage(t, out)
	if len(outImg.Layers) != 3 {
		t.Fatalf("expected 3 layers (deduped shared SRPM + extra + parent-only SRPM), got %d", len(outImg.Layers))
	}

	// The parent's layers come first and stay in its own order, then the fresh
	// content it did not already provide.
	assertSRPMLayer(t, "layer 0", outImg.Layers[0], parentOnly, "pkg-parent-only")
	assertSRPMLayer(t, "layer 1", outImg.Layers[1], shared, "pkg-shared")
	assertExtraSourceLayer(t, "layer 2", outImg.Layers[2], "./extra-file.txt", "extra content")
}

// TestMergeCombinesDistinctParents verifies that a merge-only build (no fresh
// sources) combines the layers of multiple parents, deduplicating the SRPM they
// share while keeping the ones they don't.
func TestMergeCombinesDistinctParents(t *testing.T) {
	srpmA := buildTestSRPMNamed(t, "pkg-a", "1.0")
	srpmB := buildTestSRPMNamed(t, "pkg-b", "2.0")
	srpmC := buildTestSRPMNamed(t, "pkg-c", "3.0")

	// Each parent contributes something the other does not: p1 has A and B,
	// p2 has A and C. Only the shared A may be deduplicated.
	srpmDir := func(srpms ...string) string {
		d := t.TempDir()
		for _, s := range srpms {
			copyFile(t, s, filepath.Join(d, filepath.Base(s)))
		}
		return d
	}

	p1 := t.TempDir()
	if err := gobsi.BuildSourceImage(gobsi.BuildConfig{SRPMDir: srpmDir(srpmA, srpmB), OutputDir: p1}); err != nil {
		t.Fatalf("building parent 1: %v", err)
	}
	if got := len(readManifest(t, p1).Layers); got != 2 {
		t.Fatalf("expected parent 1 to have 2 layers, got %d", got)
	}
	p2 := t.TempDir()
	if err := gobsi.BuildSourceImage(gobsi.BuildConfig{SRPMDir: srpmDir(srpmA, srpmC), OutputDir: p2}); err != nil {
		t.Fatalf("building parent 2: %v", err)
	}
	if got := len(readManifest(t, p2).Layers); got != 2 {
		t.Fatalf("expected parent 2 to have 2 layers, got %d", got)
	}

	out := t.TempDir()
	err := gobsi.BuildSourceImage(gobsi.BuildConfig{
		MergeDirs: []string{p1, p2},
		OutputDir: out,
	})
	if err != nil {
		t.Fatalf("building merge-only image: %v", err)
	}

	outImg := loadImage(t, out)
	if len(outImg.Layers) != 3 {
		t.Fatalf("expected 3 layers (A + B + C, A's duplicate dropped), got %d", len(outImg.Layers))
	}

	// p1 contributes A then B; p2's A is the dropped duplicate, leaving C.
	assertSRPMLayer(t, "layer 0", outImg.Layers[0], srpmA, "pkg-a")
	assertSRPMLayer(t, "layer 1", outImg.Layers[1], srpmB, "pkg-b")
	assertSRPMLayer(t, "layer 2", outImg.Layers[2], srpmC, "pkg-c")
}

// TestMergeForeignGzipLayerDeduplicates covers merging a source image whose
// layers were gzip-compressed by another tool. Such a layer can pack the same
// tar as a fresh gobsi layer but have different gzip bytes, so a different
// digest; it must still deduplicate by the artifact it carries.
func TestMergeForeignGzipLayerDeduplicates(t *testing.T) {
	srpmFile := buildTestSRPM(t)
	srpmDir := filepath.Dir(srpmFile)

	// A gobsi image, then a copy with its layers re-gzipped by another encoder.
	gobsiImg := t.TempDir()
	if err := gobsi.BuildSourceImage(gobsi.BuildConfig{SRPMDir: srpmDir, OutputDir: gobsiImg}); err != nil {
		t.Fatalf("building gobsi image: %v", err)
	}
	foreignImg := regzippedImage(t, gobsiImg)

	// Sanity: the foreign layer holds the same tar and artifact as gobsi's own,
	// but is a different blob. Otherwise the merge below could deduplicate by
	// layer digest and the test would prove nothing.
	gobsiLayers := loadImage(t, gobsiImg).Layers
	foreignLayers := loadImage(t, foreignImg).Layers
	if len(gobsiLayers) != 1 || len(foreignLayers) != 1 {
		t.Fatalf("expected 1 layer in each image, got gobsi=%d foreign=%d", len(gobsiLayers), len(foreignLayers))
	}
	if foreignLayers[0].Descriptor.Digest == gobsiLayers[0].Descriptor.Digest {
		t.Fatalf("re-gzipped layer has gobsi's own digest %s", gobsiLayers[0].Descriptor.Digest)
	}
	if foreignLayers[0].DiffID != gobsiLayers[0].DiffID {
		t.Fatalf("diff ID changed by re-gzipping: got %s, want %s", foreignLayers[0].DiffID, gobsiLayers[0].DiffID)
	}
	foreignInner, err := oci.InnerArtifactHash(foreignLayers[0].BlobPath)
	if err != nil {
		t.Fatalf("reading foreign inner hash: %v", err)
	}
	gobsiInner, err := oci.InnerArtifactHash(gobsiLayers[0].BlobPath)
	if err != nil {
		t.Fatalf("reading gobsi inner hash: %v", err)
	}
	if foreignInner == "" || foreignInner != gobsiInner {
		t.Fatalf("inner hash mismatch: foreign=%q gobsi=%q", foreignInner, gobsiInner)
	}

	// Build fresh from the same SRPM, merging the foreign image: the fresh
	// layer must deduplicate against the foreign parent layer, which is kept.
	out := t.TempDir()
	err = gobsi.BuildSourceImage(gobsi.BuildConfig{
		SRPMDir:   srpmDir,
		MergeDirs: []string{foreignImg},
		OutputDir: out,
	})
	if err != nil {
		t.Fatalf("building merged image: %v", err)
	}

	outImg := loadImage(t, out)
	if len(outImg.Layers) != 1 {
		t.Fatalf("expected 1 layer (duplicate dropped), got %d", len(outImg.Layers))
	}
	if got, want := outImg.Layers[0].Descriptor.Digest, foreignLayers[0].Descriptor.Digest; got != want {
		t.Errorf("surviving layer digest: got %s, want the parent's %s", got, want)
	}

	assertSRPMLayer(t, "surviving layer", outImg.Layers[0], srpmFile, "testpkg")
}

func TestMergeNoInputIsError(t *testing.T) {
	err := gobsi.BuildSourceImage(gobsi.BuildConfig{OutputDir: t.TempDir()})
	if err == nil {
		t.Fatal("expected error when no input is provided")
	}
	if want := "provide at least one input"; !strings.Contains(err.Error(), want) {
		t.Errorf("error %q does not mention %q", err, want)
	}
}

// TestMergeSelfIsError verifies that an output directory given as its own merge
// source is rejected. Merging an image into itself is a no-op, so gobsi treats
// it as a mistake rather than quietly accepting it.
func TestMergeSelfIsError(t *testing.T) {
	extraDir := t.TempDir()
	os.WriteFile(filepath.Join(extraDir, "x.txt"), []byte("x contents"), 0o644)

	out := t.TempDir()
	if err := gobsi.BuildSourceImage(gobsi.BuildConfig{ExtraDirs: []string{extraDir}, OutputDir: out}); err != nil {
		t.Fatalf("building image: %v", err)
	}
	before := len(loadImage(t, out).Layers)

	err := gobsi.BuildSourceImage(gobsi.BuildConfig{
		MergeDirs: []string{out},
		OutputDir: out,
	})
	if err == nil {
		t.Fatal("expected error when merging the output directory into itself, got nil")
	}
	if want := "cannot merge an image into itself"; !strings.Contains(err.Error(), want) {
		t.Errorf("error %q does not mention %q", err, want)
	}

	// The rejected build must leave the existing image intact.
	img := loadImage(t, out)
	if got := len(img.Layers); got != before {
		t.Errorf("layer count changed after the rejected build: before=%d after=%d", before, got)
	}
	for _, l := range img.Layers {
		info, err := os.Stat(l.BlobPath)
		if err != nil {
			t.Errorf("layer blob missing after the rejected build: %v", err)
			continue
		}
		if info.Size() == 0 {
			t.Errorf("layer blob is empty: %s", l.BlobPath)
		}
	}
}

// copyFile copies src to dst.
func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("reading %s: %v", src, err)
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		t.Fatalf("writing %s: %v", dst, err)
	}
}

// regzippedImage builds a new OCI image layout that is a copy of the one at
// srcDir with every layer re-gzipped at gzip.BestCompression, a level gobsi
// does not use, mimicking layers compressed by another tool. The tars,
// annotations, and diff IDs are preserved; the layer digests change.
func regzippedImage(t *testing.T, srcDir string) string {
	t.Helper()

	src, err := oci.LoadImage(srcDir)
	if err != nil {
		t.Fatalf("loading source image: %v", err)
	}

	dst := t.TempDir()
	blobDir := filepath.Join(dst, "blobs", "sha256")
	if err := os.MkdirAll(blobDir, 0o755); err != nil {
		t.Fatalf("mkdir blobs: %v", err)
	}
	writeBlob := func(data []byte) digest.Digest {
		d := digest.FromBytes(data)
		if err := os.WriteFile(filepath.Join(blobDir, d.Encoded()), data, 0o644); err != nil {
			t.Fatalf("writing blob: %v", err)
		}
		return d
	}

	var layers []ocispec.Descriptor
	var diffIDs []digest.Digest
	for _, l := range src.Layers {
		blob, err := os.ReadFile(l.BlobPath)
		if err != nil {
			t.Fatalf("reading layer blob: %v", err)
		}
		var buf bytes.Buffer
		gz, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		if err != nil {
			t.Fatalf("creating gzip writer: %v", err)
		}
		if _, err := gz.Write(uncompressedLayer(t, blob)); err != nil {
			t.Fatalf("gzipping layer: %v", err)
		}
		if err := gz.Close(); err != nil {
			t.Fatalf("closing gzip writer: %v", err)
		}
		gzData := buf.Bytes()
		dgst := writeBlob(gzData)

		desc := l.Descriptor
		desc.MediaType = ocispec.MediaTypeImageLayerGzip
		desc.Digest = dgst
		desc.Size = int64(len(gzData))
		layers = append(layers, desc)
		diffIDs = append(diffIDs, l.DiffID)
	}

	config := ocispec.Image{
		Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"},
		RootFS:   ocispec.RootFS{Type: "layers", DiffIDs: diffIDs},
	}
	configData, err := json.Marshal(config)
	if err != nil {
		t.Fatalf("marshaling config: %v", err)
	}
	configDigest := writeBlob(configData)

	manifest := ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config: ocispec.Descriptor{
			MediaType: ocispec.MediaTypeImageConfig,
			Digest:    configDigest,
			Size:      int64(len(configData)),
		},
		Layers: layers,
	}
	manifestData, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("marshaling manifest: %v", err)
	}
	manifestDigest := writeBlob(manifestData)

	index := ocispec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageIndex,
		Manifests: []ocispec.Descriptor{{
			MediaType: ocispec.MediaTypeImageManifest,
			Digest:    manifestDigest,
			Size:      int64(len(manifestData)),
		}},
	}
	indexData, err := json.Marshal(index)
	if err != nil {
		t.Fatalf("marshaling index: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dst, "index.json"), indexData, 0o644); err != nil {
		t.Fatalf("writing index.json: %v", err)
	}

	layoutData, err := json.Marshal(ocispec.ImageLayout{Version: ocispec.ImageLayoutVersion})
	if err != nil {
		t.Fatalf("marshaling oci-layout: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dst, "oci-layout"), layoutData, 0o644); err != nil {
		t.Fatalf("writing oci-layout: %v", err)
	}

	return dst
}
