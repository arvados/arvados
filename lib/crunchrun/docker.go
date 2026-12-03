// Copyright (C) The Arvados Authors. All rights reserved.
//
// SPDX-License-Identifier: AGPL-3.0
package crunchrun

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"git.arvados.org/arvados.git/sdk/go/arvados"
	dockercontainer "github.com/docker/docker/api/types/container"
	dockerclient "github.com/docker/docker/client"
	"github.com/docker/docker/pkg/jsonmessage"
)

// Docker daemon won't let you set a limit less than ~10 MiB
const minDockerRAM = int64(16 * 1024 * 1024)

// DockerAPIVersion is the API version we use to communicate with the
// docker service. We were standardized on Docker 28 when 3.2.0 released, so
// we use its corresponding API version. See
// https://docs.docker.com/reference/api/engine/.
const DockerAPIVersion = "1.48"

// Number of consecutive "inspect container" failures before
// concluding Docker is unresponsive, giving up, and cancelling the
// container.
const dockerWatchdogThreshold = 5

type dockerExecutor struct {
	containerUUID    string
	logf             func(string, ...interface{})
	watchdogInterval time.Duration
	dockerclient     *dockerclient.Client
	containerID      string
	savedIPAddress   atomic.Value
	doneIO           chan struct{}
	errIO            error
}

func newDockerExecutor(containerUUID string, logf func(string, ...interface{}), watchdogInterval time.Duration) (*dockerExecutor, error) {
	// API version 1.21 corresponds to Docker 1.9, which is
	// currently the minimum version we want to support.
	client, err := dockerclient.NewClient(dockerclient.DefaultDockerHost, DockerAPIVersion, nil, nil)
	if watchdogInterval < 1 {
		watchdogInterval = time.Minute * 2
	}
	return &dockerExecutor{
		containerUUID:    containerUUID,
		logf:             logf,
		watchdogInterval: watchdogInterval,
		dockerclient:     client,
	}, err
}

func (e *dockerExecutor) Runtime() string {
	v, _ := e.dockerclient.ServerVersion(context.Background())
	info := ""
	for _, cv := range v.Components {
		if info != "" {
			info += ", "
		}
		info += cv.Name + " " + cv.Version
	}
	if info == "" {
		info = "(unknown version)"
	}
	return "docker " + info
}

// LoadImage ensures the image in imageTarballPath is present in the
// local Docker image store, and returns the reference to use when
// creating a container from it.
//
// imageID is the ID recorded in the image collection (the tarball's
// file name). Depending on which Docker image store the image was
// registered from, and which store this daemon uses, that may be
// either the image's config digest (classic store) or its manifest
// digest (containerd store) -- so the local image can have a
// different ID than the recorded one. See
// https://github.com/arvados/arvados/issues/488. LoadImage resolves
// the local ID using the digests in the tarball itself and the IDs
// Docker reports when loading it.
func (e *dockerExecutor) LoadImage(imageID string, imageTarballPath string, container arvados.Container, arvMountPoint string,
	containerClient *arvados.Client) (string, error) {
	if _, ok := e.inspectID(imageID); ok {
		// already loaded
		return imageID, nil
	}

	// The image might already be loaded under the other kind of
	// digest. Check that before reading the whole tarball.
	candidates := e.tarballImageIDs(imageID, imageTarballPath)
	if id, ok := e.resolveImageID(imageID, candidates); ok {
		return id, nil
	}

	f, err := os.Open(imageTarballPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	resp, err := e.dockerclient.ImageLoad(context.TODO(), f, true)
	if err != nil {
		return "", fmt.Errorf("ImageLoad: %w", err)
	}
	defer resp.Body.Close()
	var loadedIDs, loadedRefs []string
	dec := json.NewDecoder(resp.Body)
	for {
		var message jsonmessage.JSONMessage
		err = dec.Decode(&message)
		if err == io.EOF {
			break
		} else if err != nil {
			return "", fmt.Errorf("could not parse Docker response: %w", err)
		}
		if message.Error != nil {
			return "", fmt.Errorf("ImageLoad: %w", message.Error)
		}
		// message.Stream is typically "Loaded image:
		// hello-world:latest\n" or "Loaded image ID:
		// sha256:...\n", one message per image/tag.
		for _, line := range strings.Split(message.Stream, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			e.logf("%s", line)
			if id, ok := strings.CutPrefix(line, "Loaded image ID: "); ok {
				loadedIDs = append(loadedIDs, id)
			} else if ref, ok := strings.CutPrefix(line, "Loaded image: "); ok {
				loadedRefs = append(loadedRefs, ref)
			}
		}
	}

	if _, ok := e.inspectID(imageID); ok {
		return imageID, nil
	}
	// If Docker told us exactly which image it loaded, that is
	// also a candidate. With more than one image in the tarball
	// we can't tell which one is meant.
	if len(loadedIDs) == 1 {
		candidates = append(candidates, loadedIDs[0])
	} else if len(loadedIDs) == 0 && len(loadedRefs) == 1 {
		candidates = append(candidates, loadedRefs[0])
	}
	if id, ok := e.resolveImageID(imageID, candidates); ok {
		return id, nil
	}
	if imageID == "" {
		// Caller didn't specify an image ID (e.g., test
		// suites and diagnostics, which refer to the image
		// by tag), so there's nothing to resolve.
		return "", nil
	}
	return "", fmt.Errorf("image %s was loaded from %s but cannot be found in the Docker image store (Docker reported: %q)",
		imageID, path.Base(imageTarballPath), append(loadedIDs, loadedRefs...))
}

// tarballImageIDs returns the image IDs, other than recordedID,
// under which the image in the tarball might be stored locally.
func (e *dockerExecutor) tarballImageIDs(recordedID, imageTarballPath string) []string {
	configDigests, indexDigest, err := imageTarballDigests(imageTarballPath)
	if err != nil {
		e.logf("could not read image digests from %s, will rely on the IDs Docker reports when loading it: %s", path.Base(imageTarballPath), err)
		return nil
	}
	var ids []string
	if len(configDigests) == 1 {
		ids = append(ids, configDigests[0])
	}
	if indexDigest != "" {
		ids = append(ids, indexDigest)
	}
	return slices.DeleteFunc(ids, func(id string) bool { return id == recordedID })
}

// resolveImageID returns the local ID of the first candidate that is
// present in the Docker image store.
func (e *dockerExecutor) resolveImageID(recordedID string, candidates []string) (string, bool) {
	for _, ref := range candidates {
		if id, ok := e.inspectID(ref); ok {
			if recordedID != "" {
				e.logf("Image recorded as %s is in the local image store as %s", recordedID, id)
			}
			return id, true
		}
	}
	return "", false
}

// inspectID returns the local image ID of ref, if ref is present in
// the Docker image store.
func (e *dockerExecutor) inspectID(ref string) (string, bool) {
	if ref == "" {
		return "", false
	}
	info, _, err := e.dockerclient.ImageInspectWithRaw(context.TODO(), ref)
	if err != nil {
		return "", false
	}
	return info.ID, true
}

func (e *dockerExecutor) config(spec containerSpec) (dockercontainer.Config, dockercontainer.HostConfig) {
	e.logf("Creating Docker container")
	cfg := dockercontainer.Config{
		Image:        spec.Image,
		Cmd:          spec.Command,
		WorkingDir:   spec.WorkingDir,
		Volumes:      map[string]struct{}{},
		OpenStdin:    spec.Stdin != nil,
		StdinOnce:    spec.Stdin != nil,
		AttachStdin:  spec.Stdin != nil,
		AttachStdout: true,
		AttachStderr: true,
	}
	if cfg.WorkingDir == "." {
		cfg.WorkingDir = ""
	}
	for k, v := range spec.Env {
		cfg.Env = append(cfg.Env, k+"="+v)
	}
	if spec.RAM > 0 && spec.RAM < minDockerRAM {
		spec.RAM = minDockerRAM
	}
	hostCfg := dockercontainer.HostConfig{
		LogConfig: dockercontainer.LogConfig{
			Type: "none",
		},
		NetworkMode: dockercontainer.NetworkMode("none"),
		Resources: dockercontainer.Resources{
			CgroupParent: spec.CgroupParent,
			NanoCPUs:     int64(spec.VCPUs) * 1000000000,
			Memory:       spec.RAM, // RAM
			MemorySwap:   spec.RAM, // RAM+swap
			KernelMemory: spec.RAM, // kernel portion
		},
	}
	if spec.GPUStack == "cuda" && spec.GPUDeviceCount > 0 {
		var deviceIds []string
		if cudaVisibleDevices := os.Getenv("CUDA_VISIBLE_DEVICES"); cudaVisibleDevices != "" {
			// If a resource manager such as slurm or LSF told
			// us to select specific devices we need to propagate that.
			deviceIds = strings.Split(cudaVisibleDevices, ",")
		}

		deviceCount := spec.GPUDeviceCount
		if len(deviceIds) > 0 {
			// Docker won't accept both non-empty
			// DeviceIDs and a non-zero Count
			//
			// (it turns out "Count" is a dumb fallback
			// that just allocates device 0, 1, 2, ...,
			// Count-1)
			deviceCount = 0
		}

		// Capabilities are confusing.  The driver has generic
		// capabilities "gpu" and "nvidia" but then there's
		// additional capabilities "compute" and "utility"
		// that are passed to nvidia-container-cli.
		//
		// "compute" means include the CUDA libraries and
		// "utility" means include the CUDA utility programs
		// (like nvidia-smi).
		//
		// https://github.com/moby/moby/blob/7b9275c0da707b030e62c96b679a976f31f929d3/daemon/nvidia_linux.go#L37
		// https://github.com/containerd/containerd/blob/main/contrib/nvidia/nvidia.go
		hostCfg.Resources.DeviceRequests = append(hostCfg.Resources.DeviceRequests, dockercontainer.DeviceRequest{
			Driver:       "nvidia",
			Count:        deviceCount,
			DeviceIDs:    deviceIds,
			Capabilities: [][]string{[]string{"gpu", "nvidia", "compute", "utility"}},
		})
	}
	if spec.GPUStack == "rocm" && spec.GPUDeviceCount > 0 {
		// there's no container toolkit or builtin Docker
		// support for ROCm so we just provide the devices to
		// the container ourselves.

		// fortunately, the minimum version of this seems to be this:
		// rendergroup=$(getent group render | cut -d: -f3)
		// videogroup=$(getent group video | cut -d: -f3)
		// docker run -it --device=/dev/kfd --device=/dev/dri/renderD128 --user $(id -u) --group-add $videogroup --group-add $rendergroup "$@"

		hostCfg.Devices = append(hostCfg.Devices, dockercontainer.DeviceMapping{
			PathInContainer:   "/dev/kfd",
			PathOnHost:        "/dev/kfd",
			CgroupPermissions: "rwm",
		})
		info, _ := os.Stat("/dev/kfd")
		if stat, ok := info.Sys().(*syscall.Stat_t); ok {
			// Make sure the container has access
			// to the group id that allow it to
			// access the device.
			hostCfg.GroupAdd = append(hostCfg.GroupAdd, fmt.Sprintf("%v", stat.Gid))
		}

		var deviceIndexes []int
		if amdVisibleDevices := os.Getenv("AMD_VISIBLE_DEVICES"); amdVisibleDevices != "" {
			// If a resource manager/dispatcher told us to
			// select specific devices, so we need to
			// propagate that.
			for _, dev := range strings.Split(amdVisibleDevices, ",") {
				intDev, err := strconv.Atoi(dev)
				if err != nil {
					continue
				}
				deviceIndexes = append(deviceIndexes, intDev)
			}
		} else {
			// Try every device, we'll check below to see
			// which ones actually exists.
			for i := 0; i < 128; i++ {
				deviceIndexes = append(deviceIndexes, i)
			}
		}
		for _, intDev := range deviceIndexes {
			devPath := fmt.Sprintf("/dev/dri/renderD%v", 128+intDev)
			info, err := os.Stat(devPath)
			if err != nil {
				continue
			}
			hostCfg.Devices = append(hostCfg.Devices, dockercontainer.DeviceMapping{
				PathInContainer:   devPath,
				PathOnHost:        devPath,
				CgroupPermissions: "rwm",
			})
			if stat, ok := info.Sys().(*syscall.Stat_t); ok {
				// Make sure the container has access
				// to the group id that allow it to
				// access the device.
				if !slices.Contains(hostCfg.GroupAdd, fmt.Sprintf("%v", stat.Gid)) {
					hostCfg.GroupAdd = append(hostCfg.GroupAdd, fmt.Sprintf("%v", stat.Gid))
				}
			}
		}
	}

	for path, mount := range spec.BindMounts {
		bind := mount.HostPath + ":" + path
		if mount.ReadOnly {
			bind += ":ro"
		}
		hostCfg.Binds = append(hostCfg.Binds, bind)
	}
	if spec.EnableNetwork {
		hostCfg.NetworkMode = dockercontainer.NetworkMode(spec.NetworkMode)
	}
	return cfg, hostCfg
}

func (e *dockerExecutor) Create(spec containerSpec) error {
	cfg, hostCfg := e.config(spec)
	created, err := e.dockerclient.ContainerCreate(context.TODO(), &cfg, &hostCfg, nil, nil, e.containerUUID)
	if err != nil {
		return fmt.Errorf("While creating container: %v", err)
	}
	e.containerID = created.ID
	return e.startIO(spec.Stdin, spec.Stdout, spec.Stderr)
}

func (e *dockerExecutor) Pid() int {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(10*time.Second))
	defer cancel()
	ctr, err := e.dockerclient.ContainerInspect(ctx, e.containerID)
	if err == nil && ctr.State != nil {
		return ctr.State.Pid
	} else {
		return 0
	}
}

func (e *dockerExecutor) Start() error {
	return e.dockerclient.ContainerStart(context.TODO(), e.containerID, dockercontainer.StartOptions{})
}

func (e *dockerExecutor) Stop() error {
	err := e.dockerclient.ContainerRemove(context.TODO(), e.containerID, dockercontainer.RemoveOptions{Force: true})
	if err != nil && strings.Contains(err.Error(), "No such container: "+e.containerID) {
		err = nil
	}
	return err
}

// Wait for the container to terminate, capture the exit code, and
// wait for stdout/stderr logging to finish.
func (e *dockerExecutor) Wait(ctx context.Context) (int, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	watchdogErr := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(e.watchdogInterval)
		defer ticker.Stop()
		for range ticker.C {
			dctx, dcancel := context.WithDeadline(ctx, time.Now().Add(e.watchdogInterval))
			ctr, err := e.dockerclient.ContainerInspect(dctx, e.containerID)
			dcancel()
			if ctx.Err() != nil {
				// Either the container already
				// exited, or our caller is trying to
				// kill it.
				return
			} else if err != nil {
				watchdogErr <- fmt.Errorf("error inspecting container: %s", err)
			} else if ctr.State == nil || !(ctr.State.Running || ctr.State.Status == "created") {
				watchdogErr <- fmt.Errorf("container is not running: State=%v", ctr.State)
			} else {
				watchdogErr <- nil
			}
		}
	}()

	waitOk, waitErr := e.dockerclient.ContainerWait(ctx, e.containerID, dockercontainer.WaitConditionNotRunning)
	errors := 0
	for {
		select {
		case waitBody := <-waitOk:
			// wait for stdout/stderr to complete
			select {
			case <-e.doneIO:
				return int(waitBody.StatusCode), nil
			case <-time.After(5 * time.Minute):
				return -1, fmt.Errorf("container finished, but stdout/stderr did not complete: timed out")
			case <-ctx.Done():
				return -1, fmt.Errorf("container finished, but stdout/stderr did not complete: %w", ctx.Err())
			}
		case err := <-waitErr:
			return -1, fmt.Errorf("container wait: %v", err)

		case <-ctx.Done():
			return -1, ctx.Err()

		case err := <-watchdogErr:
			if err == nil {
				errors = 0
			} else {
				e.logf("docker watchdog: %s", err)
				errors++
				if errors >= dockerWatchdogThreshold {
					e.logf("docker watchdog: giving up")
					return -1, err
				}
			}
		}
	}
}

func (e *dockerExecutor) startIO(stdin io.Reader, stdout, stderr io.Writer) error {
	resp, err := e.dockerclient.ContainerAttach(context.TODO(), e.containerID, dockercontainer.AttachOptions{
		Stream: true,
		Stdin:  stdin != nil,
		Stdout: true,
		Stderr: true,
	})
	if err != nil {
		return fmt.Errorf("error attaching container stdin/stdout/stderr streams: %v", err)
	}
	var errStdin error
	if stdin != nil {
		go func() {
			errStdin = e.handleStdin(stdin, resp.Conn, resp.CloseWrite)
		}()
	}
	e.doneIO = make(chan struct{})
	go func() {
		e.errIO = e.handleStdoutStderr(stdout, stderr, resp.Reader)
		if e.errIO == nil && errStdin != nil {
			e.errIO = errStdin
		}
		close(e.doneIO)
	}()
	return nil
}

func (e *dockerExecutor) handleStdin(stdin io.Reader, conn io.Writer, closeConn func() error) error {
	defer closeConn()
	_, err := io.Copy(conn, stdin)
	if err != nil {
		return fmt.Errorf("While writing to docker container on stdin: %v", err)
	}
	return nil
}

// Handle docker log protocol; see
// https://docs.docker.com/engine/reference/api/docker_remote_api_v1.15/#attach-to-a-container
func (e *dockerExecutor) handleStdoutStderr(stdout, stderr io.Writer, reader io.Reader) error {
	header := make([]byte, 8)
	var err error
	for err == nil {
		_, err = io.ReadAtLeast(reader, header, 8)
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			break
		}
		readsize := int64(header[7]) | (int64(header[6]) << 8) | (int64(header[5]) << 16) | (int64(header[4]) << 24)
		if header[0] == 1 {
			_, err = io.CopyN(stdout, reader, readsize)
		} else {
			// stderr
			_, err = io.CopyN(stderr, reader, readsize)
		}
	}
	if err != nil {
		return fmt.Errorf("error copying stdout/stderr from docker: %v", err)
	}
	return nil
}

func (e *dockerExecutor) Close() {
	e.dockerclient.ContainerRemove(context.TODO(), e.containerID, dockercontainer.RemoveOptions{Force: true})
}

func (e *dockerExecutor) InjectCommand(ctx context.Context, detachKeys, username string, usingTTY bool, injectcmd []string) (*exec.Cmd, error) {
	cmd := exec.CommandContext(ctx, "docker", "exec", "-i", "--detach-keys="+detachKeys, "--user="+username)
	if usingTTY {
		cmd.Args = append(cmd.Args, "-t")
	}
	cmd.Args = append(cmd.Args, e.containerID)
	cmd.Args = append(cmd.Args, injectcmd...)
	return cmd, nil
}

func (e *dockerExecutor) IPAddress() (string, error) {
	if ip, ok := e.savedIPAddress.Load().(*string); ok {
		return *ip, nil
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(time.Minute))
	defer cancel()
	ctr, err := e.dockerclient.ContainerInspect(ctx, e.containerID)
	if err != nil {
		return "", fmt.Errorf("cannot get docker container info: %s", err)
	}
	ip := ctr.NetworkSettings.IPAddress
	if ip == "" {
		// TODO: try to enable networking if it wasn't
		// already enabled when the container was
		// created.
		return "", fmt.Errorf("container has no IP address")
	}
	e.savedIPAddress.Store(&ip)
	return ip, nil
}
