package oci_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/konflux-ci/gobsi/internal/oci"
	"github.com/konflux-ci/gobsi/internal/source"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestCreateLayer(t *testing.T) {

	dir := t.TempDir()
	oci.CreateOCIDirectory(dir)

	// Create a test artifact file - fake source rpm
	artifactDir := t.TempDir()
	artifactPath := filepath.Join(artifactDir, "test.src.rpm")
	artifactContent := []byte("fake srpm content")
	os.WriteFile(artifactPath, artifactContent, 0o644)

	checksum := fmt.Sprintf("%x", sha256.Sum256(artifactContent))
	artifact := source.Artifact{
		Path:       artifactPath,
		DriverName: "rpm_dir",
		Metadata: source.ArtifactMetadata{
			Name:     "test",
			Checksum: checksum,
		},
	}

	layerInfo, err := oci.CreateLayer(dir, artifact)
	if err != nil {
		t.Fatalf("CreateLayer failed: %v", err)
	}

	// Descriptor should identify a gzip-compressed OCI layer.
	if layerInfo.Descriptor.MediaType != ocispec.MediaTypeImageLayerGzip {
		t.Errorf("expected mediaType %s, got %s", ocispec.MediaTypeImageLayerGzip, layerInfo.Descriptor.MediaType)
	}

	// Blob file should exist
	blobHash := strings.TrimPrefix(string(layerInfo.Descriptor.Digest), "sha256:")
	blobPath := filepath.Join(dir, "blobs", "sha256", blobHash)
	if _, err := os.Stat(blobPath); err != nil {
		t.Fatalf("layer blob missing: %v", err)
	}
	blobData, err := os.ReadFile(blobPath)
	if err != nil {
		t.Fatalf("reading layer blob: %v", err)
	}

	// The descriptor digest and size cover the compressed blob.
	if got, want := digest.FromBytes(blobData), layerInfo.Descriptor.Digest; got != want {
		t.Errorf("descriptor digest: got %s, want %s", got, want)
	}
	if got, want := int64(len(blobData)), layerInfo.Descriptor.Size; got != want {
		t.Errorf("descriptor size: got %d, want %d", got, want)
	}

	// DiffID covers the uncompressed tar.
	gzipReader, err := gzip.NewReader(bytes.NewReader(blobData))
	if err != nil {
		t.Fatalf("opening compressed layer: %v", err)
	}
	tarData, err := io.ReadAll(gzipReader)
	if err != nil {
		t.Fatalf("decompressing layer: %v", err)
	}
	if err := gzipReader.Close(); err != nil {
		t.Fatalf("closing compressed layer: %v", err)
	}
	if got, want := layerInfo.DiffID, digest.FromBytes(tarData); got != want {
		t.Errorf("diff ID: got %s, want %s", got, want)
	}

	// Extract the uncompressed tar and verify its internal structure.
	tr := tar.NewReader(bytes.NewReader(tarData))

	foundBlob := false
	foundSymlink := false

	for {
		header, err := tr.Next()
		if err != nil {
			break
		}

		if strings.HasPrefix(header.Name, "./blobs/sha256/") && header.Typeflag == tar.TypeReg {
			foundBlob = true
		}

		if header.Name == "./rpm_dir/test.src.rpm" && header.Typeflag == tar.TypeSymlink {
			foundSymlink = true
			expectedTarget := filepath.Join("..", "blobs", "sha256", fmt.Sprintf("%x", sha256.Sum256(artifactContent)))
			if header.Linkname != expectedTarget {
				t.Errorf("symlink target: expected %s, got %s", expectedTarget, header.Linkname)
			}
		}

	}

	if !foundBlob {
		t.Error("tar missing blob entry")
	}
	if !foundSymlink {
		t.Error("tar missing symlink entry")
	}

	// 	Annotations should include checksum
	checksumAnnotation := layerInfo.Descriptor.Annotations["source.artifact.filename.checksum"]
	expectedChecksum := fmt.Sprintf("sha256:%x", sha256.Sum256(artifactContent))

	if checksumAnnotation != expectedChecksum {
		t.Errorf("expected checksum annotation %s, got %s", expectedChecksum, checksumAnnotation)
	}

	// DiffID should be set
	if layerInfo.DiffID == "" {
		t.Error("DiffID is empty")
	}

	// Gzip headers and layer tars are deterministic for identical inputs.
	repeatedDir := t.TempDir()
	if err := oci.CreateOCIDirectory(repeatedDir); err != nil {
		t.Fatalf("creating repeated OCI directory: %v", err)
	}
	repeated, err := oci.CreateLayer(repeatedDir, artifact)
	if err != nil {
		t.Fatalf("creating repeated layer: %v", err)
	}
	if repeated.Descriptor.Digest != layerInfo.Descriptor.Digest {
		t.Errorf("repeated layer digest: got %s, want %s",
			repeated.Descriptor.Digest, layerInfo.Descriptor.Digest)
	}
}
