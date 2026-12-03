// Copyright (C) The Arvados Authors. All rights reserved.
//
// SPDX-License-Identifier: AGPL-3.0

package crunchrun

import (
	"bytes"
	"context"
	"fmt"
	"io/ioutil"
	"os/exec"
	"sync"
	"time"

	"git.arvados.org/arvados.git/sdk/go/arvados"
	"git.arvados.org/arvados.git/sdk/go/arvadostest"
	dockercontainer "github.com/docker/docker/api/types/container"
	. "gopkg.in/check.v1"
)

var _ = Suite(&dockerSuite{})

type dockerSuite struct {
	executorSuite
}

func (s *dockerSuite) SetUpSuite(c *C) {
	_, err := exec.LookPath("docker")
	if err != nil {
		c.Skip("looks like docker is not installed")
	}
	s.newExecutor = func(c *C) {
		exec.Command("docker", "rm", "zzzzz-zzzzz-zzzzzzzzzzzzzzz").Run()
		var err error
		s.executor, err = newDockerExecutor("zzzzz-zzzzz-zzzzzzzzzzzzzzz", c.Logf, time.Second/2)
		c.Assert(err, IsNil)
	}
}

func (s *dockerSuite) TestLoadImageError(c *C) {
	imagefile := c.MkDir() + "/bogus-image.tar"
	err := ioutil.WriteFile(imagefile, []byte("this is not a docker image"), 0777)
	c.Assert(err, IsNil)
	_, err = s.executor.LoadImage("", imagefile, arvados.Container{}, "", nil)
	c.Assert(err, ErrorMatches, "ImageLoad: unexpected EOF")
}

// newLoggingDockerExecutor returns a docker executor whose log
// messages are also collected in the returned buffer.
func newLoggingDockerExecutor(c *C) (*dockerExecutor, *bytes.Buffer) {
	var logbuf bytes.Buffer
	var mtx sync.Mutex
	e, err := newDockerExecutor("zzzzz-zzzzz-zzzzzzzzzzzzzzz", func(f string, args ...interface{}) {
		mtx.Lock()
		defer mtx.Unlock()
		fmt.Fprintf(&logbuf, f+"\n", args...)
		c.Logf(f, args...)
	}, time.Second/2)
	c.Assert(err, IsNil)
	return e, &logbuf
}

// usesContainerdImageStore reports whether the daemon uses the
// containerd image store (as opposed to the classic graphdriver
// store).
func usesContainerdImageStore(c *C, e *dockerExecutor) bool {
	info, err := e.dockerclient.Info(context.Background())
	c.Assert(err, IsNil)
	for _, kv := range info.DriverStatus {
		if kv[0] == "driver-type" && kv[1] == "io.containerd.snapshotter.v1" {
			return true
		}
	}
	return false
}

// An image collection recorded under a digest that is not the local
// image ID must still load and run. That happens when the image was
// registered with arv-keepdocker from a Docker using the other image
// store: the classic store names an image after its config digest,
// the containerd store after its manifest digest. See
// https://github.com/arvados/arvados/issues/488
//
// This test runs the same checks against whichever image store the
// test daemon uses.
func (s *dockerSuite) TestLoadImageRecordedUnderAnyDigest(c *C) {
	const tag = "busybox:uclibc" // tag in the busybox fixture
	e, _ := newLoggingDockerExecutor(c)
	defer e.Close()
	containerdStore := usesContainerdImageStore(c, e)
	c.Logf("daemon uses containerd image store: %v", containerdStore)

	legacyTarball := arvadostest.BusyboxDockerImage(c)
	// Re-save the image from this daemon. Docker >= 25 writes OCI
	// layout format, with index.json, on either image store.
	_, err := e.LoadImage("", legacyTarball, arvados.Container{}, "", nil)
	c.Assert(err, IsNil)
	ociTarball := c.MkDir() + "/busybox-oci.tar"
	out, err := exec.Command("docker", "save", "-o", ociTarball, tag).CombinedOutput()
	c.Assert(err, IsNil, Commentf("%s", out))

	for _, trial := range []struct {
		format  string
		tarball string
	}{
		{"legacy", legacyTarball},
		{"oci", ociTarball},
	} {
		configDigests, indexDigest, err := imageTarballDigests(trial.tarball)
		c.Assert(err, IsNil)
		c.Assert(configDigests, HasLen, 1)
		if trial.format == "oci" {
			c.Assert(indexDigest, Not(Equals), "")
		}
		recordedIDs := map[string]string{
			"config digest": configDigests[0],
			"bogus":         "sha256:" + testManifestHex,
		}
		if indexDigest != "" {
			recordedIDs["manifest digest"] = indexDigest
		}
		for what, recordedID := range recordedIDs {
			comment := Commentf("%s tarball recorded under %s %s", trial.format, what, recordedID)
			c.Logf("=== %s", comment.CheckCommentString())

			// Not loaded yet: LoadImage loads the tarball
			// and returns the image's local ID.
			out, err := exec.Command("docker", "rmi", "-f", tag).CombinedOutput()
			c.Assert(err, IsNil, Commentf("%s", out))
			e, logbuf := newLoggingDockerExecutor(c)
			got, err := e.LoadImage(recordedID, trial.tarball, arvados.Container{}, "", nil)
			c.Assert(err, IsNil, comment)
			want, ok := e.inspectID(tag)
			c.Assert(ok, Equals, true, comment)
			if got != recordedID {
				// docker inspect accepts the recorded ID
				// when it is the local ID, even if it is
				// not literally the canonical form.
				c.Check(got, Equals, want, comment)
			}
			c.Check(logbuf.String(), Matches, `(?ms).*Loaded image.*`, comment)
			if got != recordedID {
				c.Check(logbuf.String(), Matches, `(?ms).*Image recorded as `+recordedID+` is in the local image store as `+got+`.*`, comment)
			}
			e.Close()

			// Already loaded: LoadImage returns the same
			// reference, without reloading the tarball --
			// except in the one case where the local ID
			// cannot be predicted from the tarball: the
			// containerd store assigns its own manifest
			// digest when importing a legacy tarball.
			e2, logbuf2 := newLoggingDockerExecutor(c)
			got2, err := e2.LoadImage(recordedID, trial.tarball, arvados.Container{}, "", nil)
			c.Assert(err, IsNil, comment)
			c.Check(got2, Equals, got, comment)
			if !(containerdStore && trial.format == "legacy" && got != recordedID) {
				c.Check(logbuf2.String(), Not(Matches), `(?ms).*Loaded image.*`, comment)
			}
			e2.Close()

			// The returned reference can be used to run a
			// container.
			s.stdout.Reset()
			s.stderr.Reset()
			s.spec.Image = got
			s.spec.Command = []string{"echo", "ok"}
			s.checkRun(c, 0)
			c.Check(s.stdout.String(), Equals, "ok\n", comment)
			s.newExecutor(c)
		}
	}
}

// If the image cannot be found after loading, LoadImage returns an
// error naming the recorded ID instead of letting container creation
// fail with "No such image".
func (s *dockerSuite) TestLoadImageNotFoundAfterLoad(c *C) {
	e, _ := newLoggingDockerExecutor(c)
	defer e.Close()
	// A valid image tarball with no manifest.json in it at all:
	// nothing to resolve from the tarball, and Docker reports
	// nothing usable either.
	tarball := writeTestTarball(c, []tarEntry{{"empty", nil}})
	_, err := e.LoadImage("sha256:"+testManifestHex, tarball, arvados.Container{}, "", nil)
	c.Check(err, NotNil)
	c.Check(err, ErrorMatches, `(?s).*(`+testManifestHex+`|ImageLoad).*`)
}

var _ = Suite(&dockerStubSuite{})

// dockerStubSuite tests don't really connect to the docker service,
// so we can run them even if docker is not installed.
type dockerStubSuite struct{}

func (s *dockerStubSuite) TestDockerContainerConfig(c *C) {
	e, err := newDockerExecutor("zzzzz-zzzzz-zzzzzzzzzzzzzzz", c.Logf, time.Second/2)
	c.Assert(err, IsNil)
	cfg, hostCfg := e.config(containerSpec{
		VCPUs:          4,
		RAM:            123123123,
		WorkingDir:     "/WorkingDir",
		Env:            map[string]string{"FOO": "bar"},
		BindMounts:     map[string]bindmount{"/mnt": {HostPath: "/hostpath", ReadOnly: true}},
		EnableNetwork:  false,
		GPUStack:       "cuda",
		GPUDeviceCount: 3,
	})
	c.Check(cfg.WorkingDir, Equals, "/WorkingDir")
	c.Check(cfg.Env, DeepEquals, []string{"FOO=bar"})
	c.Check(hostCfg.NetworkMode, Equals, dockercontainer.NetworkMode("none"))
	c.Check(hostCfg.Resources.NanoCPUs, Equals, int64(4000000000))
	c.Check(hostCfg.Resources.Memory, Equals, int64(123123123))
	c.Check(hostCfg.Resources.MemorySwap, Equals, int64(123123123))
	c.Check(hostCfg.Resources.KernelMemory, Equals, int64(123123123))
	c.Check(hostCfg.Resources.DeviceRequests, DeepEquals, []dockercontainer.DeviceRequest{{
		Driver:       "nvidia",
		Count:        3,
		Capabilities: [][]string{{"gpu", "nvidia", "compute", "utility"}},
	}})
}
