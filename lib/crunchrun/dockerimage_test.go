// Copyright (C) The Arvados Authors. All rights reserved.
//
// SPDX-License-Identifier: AGPL-3.0

package crunchrun

import (
	"archive/tar"
	"bytes"
	"os"
	"strings"

	. "gopkg.in/check.v1"
)

var _ = Suite(&imageDigestSuite{})

// imageDigestSuite tests don't need a docker daemon.
type imageDigestSuite struct{}

const (
	testConfigHex   = "53ab59f3fa1a86c6d8f75eb0b91df19190f64d1b4057886a7e45f2ccac1dd4df"
	testManifestHex = "f8b9d718c76d236592dfb0714ec1962f39194ff1d04a8af2c8d054e2e94579ce"
	testOtherHex    = "1eef760f2aeb5bca9fa74b7d87a0e608d40fc31e686ff0a5e432be811ae7497a"
)

type tarEntry struct {
	name    string
	content []byte
}

func writeTestTarball(c *C, entries []tarEntry) string {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		c.Assert(tw.WriteHeader(&tar.Header{Name: e.name, Mode: 0644, Size: int64(len(e.content)), Typeflag: tar.TypeReg}), IsNil)
		_, err := tw.Write(e.content)
		c.Assert(err, IsNil)
	}
	c.Assert(tw.Close(), IsNil)
	fnm := c.MkDir() + "/image.tar"
	c.Assert(os.WriteFile(fnm, buf.Bytes(), 0644), IsNil)
	return fnm
}

// innerLayerTar returns an uncompressed layer tar that itself
// contains a file named manifest.json, as legacy `docker save`
// layers can.
func innerLayerTar(c *C, manifest string) []byte {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	c.Assert(tw.WriteHeader(&tar.Header{Name: "manifest.json", Mode: 0644, Size: int64(len(manifest)), Typeflag: tar.TypeReg}), IsNil)
	tw.Write([]byte(manifest))
	c.Assert(tw.Close(), IsNil)
	return buf.Bytes()
}

func (s *imageDigestSuite) TestLegacyFormat(c *C) {
	fnm := writeTestTarball(c, []tarEntry{
		{"abcd/layer.tar", innerLayerTar(c, `[{"Config":"`+testOtherHex+`.json"}]`)},
		{testConfigHex + ".json", []byte(`{}`)},
		{"manifest.json", []byte(`[{"Config":"` + testConfigHex + `.json","RepoTags":null,"Layers":["abcd/layer.tar"]}]`)},
		{"repositories", []byte(`{}`)},
	})
	cfgs, idx, err := imageTarballDigests(fnm)
	c.Assert(err, IsNil)
	c.Check(cfgs, DeepEquals, []string{"sha256:" + testConfigHex})
	c.Check(idx, Equals, "")
}

func (s *imageDigestSuite) TestOCILayoutFormat(c *C) {
	fnm := writeTestTarball(c, []tarEntry{
		{"blobs/sha256/" + testConfigHex, []byte(`{}`)},
		{"blobs/sha256/" + testManifestHex, []byte(`{}`)},
		{"index.json", []byte(`{"schemaVersion":2,"manifests":[{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + testManifestHex + `"}]}`)},
		{"manifest.json", []byte(`[{"Config":"blobs/sha256/` + testConfigHex + `","RepoTags":null,"Layers":[]}]`)},
		{"oci-layout", []byte(`{"imageLayoutVersion":"1.0.0"}`)},
	})
	cfgs, idx, err := imageTarballDigests(fnm)
	c.Assert(err, IsNil)
	c.Check(cfgs, DeepEquals, []string{"sha256:" + testConfigHex})
	c.Check(idx, Equals, "sha256:"+testManifestHex)
}

func (s *imageDigestSuite) TestMultipleImages(c *C) {
	fnm := writeTestTarball(c, []tarEntry{
		{"manifest.json", []byte(`[{"Config":"` + testConfigHex + `.json"},{"Config":"` + testOtherHex + `.json"}]`)},
	})
	cfgs, _, err := imageTarballDigests(fnm)
	c.Assert(err, IsNil)
	c.Check(cfgs, DeepEquals, []string{"sha256:" + testConfigHex, "sha256:" + testOtherHex})
}

func (s *imageDigestSuite) TestManifestOutsideTail(c *C) {
	// manifest.json written before a blob larger than the tail
	// window: not found, which is a soft error for the caller.
	fnm := writeTestTarball(c, []tarEntry{
		{"manifest.json", []byte(`[{"Config":"` + testConfigHex + `.json"}]`)},
		{"big", bytes.Repeat([]byte{0}, imageTarballTailSize+4096)},
	})
	_, _, err := imageTarballDigests(fnm)
	c.Check(err, ErrorMatches, `manifest.json not found.*`)
}

func (s *imageDigestSuite) TestManifestAtTailStart(c *C) {
	// Place the manifest.json header exactly at the first block
	// of the tail window. After that header come its content
	// (512), the padding header (512), the padding, and the
	// end-of-archive marker (1024).
	pad := imageTarballTailSize - 2560
	fnm := writeTestTarball(c, []tarEntry{
		{"big", bytes.Repeat([]byte{0}, 8<<20)},
		{"manifest.json", []byte(`[{"Config":"` + testConfigHex + `.json"}]`)},
		{"padding", bytes.Repeat([]byte{'x'}, pad)},
	})
	cfgs, _, err := imageTarballDigests(fnm)
	c.Assert(err, IsNil)
	c.Check(cfgs, DeepEquals, []string{"sha256:" + testConfigHex})

	// One more block of padding puts the header just outside.
	fnm = writeTestTarball(c, []tarEntry{
		{"big", bytes.Repeat([]byte{0}, 8<<20)},
		{"manifest.json", []byte(`[{"Config":"` + testConfigHex + `.json"}]`)},
		{"padding", bytes.Repeat([]byte{'x'}, pad+512)},
	})
	_, _, err = imageTarballDigests(fnm)
	c.Check(err, ErrorMatches, `manifest.json not found.*`)
}

func (s *imageDigestSuite) TestBadInput(c *C) {
	for _, trial := range []struct {
		content []byte
		errre   string
	}{
		{nil, `manifest.json not found.*`},
		{[]byte("this is not a docker image"), `manifest.json not found.*`},
		{bytes.Repeat([]byte("ustar"), 1000), `manifest.json not found.*`},
	} {
		fnm := c.MkDir() + "/image.tar"
		c.Assert(os.WriteFile(fnm, trial.content, 0644), IsNil)
		_, _, err := imageTarballDigests(fnm)
		c.Check(err, ErrorMatches, trial.errre)
	}
	_, _, err := imageTarballDigests(c.MkDir() + "/nonexistent.tar")
	c.Check(err, NotNil)

	// Unrecognized Config value -> manifest ignored.
	fnm := writeTestTarball(c, []tarEntry{
		{"manifest.json", []byte(`[{"Config":"../../etc/passwd"}]`)},
	})
	_, _, err = imageTarballDigests(fnm)
	c.Check(err, ErrorMatches, `manifest.json not found.*`)
}

func (s *imageDigestSuite) TestParseImageIndex(c *C) {
	_, err := parseImageIndex([]byte(`{"schemaVersion":2,"manifests":[]}`))
	c.Check(err, NotNil)
	_, err = parseImageIndex([]byte(`{"schemaVersion":2,"manifests":[{"digest":"sha512:` + strings.Repeat("a", 128) + `"}]}`))
	c.Check(err, NotNil)
	d, err := parseImageIndex([]byte(`{"schemaVersion":2,"manifests":[{"digest":"sha256:` + testManifestHex + `"}]}`))
	c.Check(err, IsNil)
	c.Check(d, Equals, "sha256:"+testManifestHex)
}
