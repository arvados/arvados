// Copyright (C) The Arvados Authors. All rights reserved.
//
// SPDX-License-Identifier: AGPL-3.0

package crunchrun

import (
	"archive/tar"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"strings"
)

const (
	// imageTarballTailSize is how much of the end of an image
	// tarball we read to find manifest.json and index.json. Both
	// `docker save` formats (legacy and OCI layout) write those
	// files after all of the layer and config blobs.
	imageTarballTailSize = 4 << 20
	// imageTarballJSONMax is the largest manifest.json/index.json
	// we are willing to read.
	imageTarballJSONMax = 1 << 20
)

var sha256HexRegexp = regexp.MustCompile(`^[0-9a-f]{64}$`)

// imageTarballDigests returns the image IDs a Docker daemon might
// assign to the image in the given `docker save` tarball, without
// loading or extracting it:
//
//   - configDigests: the config digest of each image listed in
//     manifest.json ("sha256:<hex>"). This is the image ID under
//     Docker's classic (graphdriver) image store.
//
//   - indexDigest: the digest of the first manifest listed in
//     index.json ("sha256:<hex>"), if the tarball is in OCI layout
//     format (Docker >= 25). This is the image ID under Docker's
//     containerd image store, and the ID that arv-keepdocker records
//     when it runs against such a daemon.
//
// Only the last imageTarballTailSize bytes of the file are read, so
// this is cheap even for multi-GiB images on arv-mount. An error is
// returned if manifest.json is not found there; callers should treat
// that as "no extra candidates", not as a fatal error.
func imageTarballDigests(tarballPath string) (configDigests []string, indexDigest string, err error) {
	f, err := os.Open(tarballPath)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, "", err
	}
	size := fi.Size()
	// Tar headers are 512-byte aligned relative to the start of
	// the file, so the window must start on such a boundary.
	start := (size - imageTarballTailSize) / 512 * 512
	if start < 0 {
		start = 0
	}
	buf := make([]byte, size-start)
	if _, err := f.ReadAt(buf, start); err != nil && err != io.EOF {
		return nil, "", err
	}

	// Keep the *last* valid match for each name: an uncompressed
	// layer tar embedded in a legacy-format image can contain its
	// own "manifest.json", but the image's manifest.json is
	// written after every layer.
	var manifestJSON, indexJSON []byte
	for off := 0; off+512 <= len(buf); off += 512 {
		if string(buf[off+257:off+262]) != "ustar" {
			continue
		}
		name, content, ok := readTarballEntryAt(f, start+int64(off), size)
		if !ok {
			continue
		}
		switch name {
		case "manifest.json":
			if _, err := parseImageManifest(content); err == nil {
				manifestJSON = content
			}
		case "index.json":
			if _, err := parseImageIndex(content); err == nil {
				indexJSON = content
			}
		}
	}
	if manifestJSON == nil {
		return nil, "", errors.New("manifest.json not found at end of image tarball")
	}
	configDigests, _ = parseImageManifest(manifestJSON)
	if indexJSON != nil {
		indexDigest, _ = parseImageIndex(indexJSON)
	}
	return configDigests, indexDigest, nil
}

// readTarballEntryAt parses the tar header at offset off (which may
// be a PAX/GNU extension header preceding the real one) and, if it
// names manifest.json or index.json, returns the file content.
func readTarballEntryAt(f *os.File, off, size int64) (name string, content []byte, ok bool) {
	tr := tar.NewReader(io.NewSectionReader(f, off, size-off))
	hdr, err := tr.Next()
	if err != nil || hdr.Typeflag != tar.TypeReg {
		return "", nil, false
	}
	name = path.Clean(hdr.Name)
	if name != "manifest.json" && name != "index.json" {
		return "", nil, false
	}
	if hdr.Size > imageTarballJSONMax {
		return "", nil, false
	}
	content, err = io.ReadAll(io.LimitReader(tr, imageTarballJSONMax))
	if err != nil || int64(len(content)) != hdr.Size {
		return "", nil, false
	}
	return name, content, true
}

// parseImageManifest returns the config digest of each image in a
// `docker save` manifest.json. The Config field is "<hex>.json" in
// the legacy format and "blobs/sha256/<hex>" in OCI layout format.
func parseImageManifest(buf []byte) ([]string, error) {
	var entries []struct {
		Config string
	}
	if err := json.Unmarshal(buf, &entries); err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, errors.New("manifest.json lists no images")
	}
	var digests []string
	for _, e := range entries {
		hex := e.Config
		if strings.HasPrefix(hex, "blobs/sha256/") {
			hex = strings.TrimPrefix(hex, "blobs/sha256/")
		} else {
			hex = strings.TrimSuffix(path.Base(hex), ".json")
		}
		if !sha256HexRegexp.MatchString(hex) {
			return nil, fmt.Errorf("unrecognized Config %q in manifest.json", e.Config)
		}
		digests = append(digests, "sha256:"+hex)
	}
	return digests, nil
}

// parseImageIndex returns the digest of the first manifest in an
// OCI image layout index.json.
func parseImageIndex(buf []byte) (string, error) {
	var index struct {
		SchemaVersion int
		Manifests     []struct {
			Digest string
		}
	}
	if err := json.Unmarshal(buf, &index); err != nil {
		return "", err
	}
	if index.SchemaVersion != 2 || len(index.Manifests) == 0 {
		return "", errors.New("index.json lists no manifests")
	}
	d := index.Manifests[0].Digest
	if !strings.HasPrefix(d, "sha256:") || !sha256HexRegexp.MatchString(d[7:]) {
		return "", fmt.Errorf("unrecognized digest %q in index.json", d)
	}
	return d, nil
}
