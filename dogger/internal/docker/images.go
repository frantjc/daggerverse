package docker

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/distribution/reference"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	"github.com/moby/moby/api/pkg/authconfig"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/registry"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/frantjc/daggerverse/dogger/internal/shim"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/jsonstream"
	"github.com/moby/moby/api/types/storage"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// Image is a Docker image: a Dagger container that containers run from.
type Image struct {
	ID           string
	ctr          *core.Container
	RepoTags     []string
	RepoDigests  []string
	Created      time.Time
	Config       dockerspec.DockerOCIImageConfig
	Os           string
	Architecture string
	Variant      string
}

func (img *Image) familiarTags() []string {
	tags := []string{}
	for _, t := range img.RepoTags {
		tags = append(tags, familiar(t))
	}
	return tags
}

func (img *Image) familiarDigests() []string {
	digests := []string{}
	for _, d := range img.RepoDigests {
		digests = append(digests, familiar(d))
	}
	return digests
}

// lookupImage finds an image by reference, ID or unique ID prefix.
func (d *Daemon) lookupImage(s string) (*Image, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lookupImageLocked(s)
}

func (d *Daemon) lookupImageLocked(s string) (*Image, error) {
	if img, ok := d.images[s]; ok {
		return img, nil
	}
	if r, err := parseRef(s); err == nil {
		normalized := r.String()
		for _, img := range d.images {
			if slices.Contains(img.RepoTags, normalized) || slices.Contains(img.RepoDigests, normalized) {
				return img, nil
			}
			if digestOf(r) != "" && strings.TrimPrefix(img.ID, "sha256:") == strings.TrimPrefix(digestOf(r), "sha256:") {
				return img, nil
			}
		}
	}

	prefix := strings.TrimPrefix(s, "sha256:")
	if prefix != "" && strings.Trim(prefix, "0123456789abcdef") == "" {
		var match *Image
		for id, img := range d.images {
			if strings.HasPrefix(strings.TrimPrefix(id, "sha256:"), prefix) {
				if match != nil && match != img {
					return nil, errBadRequest("multiple IDs found with provided prefix: %s", s)
				}
				match = img
			}
		}
		if match != nil {
			return match, nil
		}
	}

	return nil, errNotFound("No such image: %s", familiar(normalizeRef(s)))
}

// registerImage adds an image, or merges it into the image with the same ID,
// moving the given tags to it.
func (d *Daemon) registerImage(img *Image, tags ...string) *Image {
	d.mu.Lock()
	defer d.mu.Unlock()
	if existing, ok := d.images[img.ID]; ok {
		for _, dg := range img.RepoDigests {
			if !slices.Contains(existing.RepoDigests, dg) {
				existing.RepoDigests = append(existing.RepoDigests, dg)
			}
		}
		img = existing
	} else {
		d.images[img.ID] = img
	}
	for _, t := range tags {
		d.tagLocked(img, t)
	}
	return img
}

func (d *Daemon) tagLocked(img *Image, tag string) {
	for _, other := range d.images {
		if other != img {
			other.RepoTags = slices.DeleteFunc(other.RepoTags, func(t string) bool { return t == tag })
		}
	}
	if !slices.Contains(img.RepoTags, tag) {
		img.RepoTags = append(img.RepoTags, tag)
	}
}

// containerMeta is the image config that Dagger reports of a container.
type containerMeta struct {
	Entrypoint   []string
	DefaultArgs  []string
	User         string
	Workdir      string
	Platform     string
	EnvVariables []struct{ Name, Value string }
	Labels       []struct{ Name, Value string }
	ExposedPorts []struct {
		Port     int
		Protocol string
	}
}

type healthcheckMeta struct {
	Args          []string
	Shell         bool
	Interval      string
	Timeout       string
	StartPeriod   string
	StartInterval string
	Retries       int
}

func parseDuration(s string) time.Duration {
	if s == "" {
		return 0
	}
	dur, err := time.ParseDuration(s)
	if err != nil {
		return 0
	}
	return dur
}

// newImage makes an Image of the given container, asking Dagger for its
// config in one query.
func (d *Daemon) newImage(ctx context.Context, id string, ctr *core.Container) (*Image, error) {
	ctrID, err := ctr.ID(ctx)
	if err != nil {
		return nil, err
	}
	if id == "" {
		sum := sha256.Sum256([]byte(ctrID))
		id = "sha256:" + hex.EncodeToString(sum[:])
	}

	var out struct {
		Node containerMeta `json:"node"`
	}
	if err := d.opts.Client.Do(ctx, &dagger.Request{
		Query: `query($id: ID!) { node(id: $id) { ... on Container {
			entrypoint defaultArgs user workdir platform
			envVariables { name value }
			labels { name value }
			exposedPorts { port protocol }
		} } }`,
		Variables: map[string]any{"id": ctrID},
	}, &dagger.Response{Data: &out}); err != nil {
		return nil, fmt.Errorf("read image config: %w", err)
	}
	meta := out.Node

	img := &Image{
		ID:      id,
		ctr:     ctr,
		Created: time.Now().UTC(),
		Config: dockerspec.DockerOCIImageConfig{
			ImageConfig: ocispec.ImageConfig{
				User:       meta.User,
				Entrypoint: meta.Entrypoint,
				Cmd:        meta.DefaultArgs,
				WorkingDir: meta.Workdir,
				Labels:     map[string]string{},
			},
		},
	}
	for _, e := range meta.EnvVariables {
		img.Config.Env = append(img.Config.Env, e.Name+"="+e.Value)
	}
	for _, l := range meta.Labels {
		img.Config.Labels[l.Name] = l.Value
	}
	for _, p := range meta.ExposedPorts {
		if img.Config.ExposedPorts == nil {
			img.Config.ExposedPorts = map[string]struct{}{}
		}
		img.Config.ExposedPorts[fmt.Sprintf("%d/%s", p.Port, strings.ToLower(p.Protocol))] = struct{}{}
	}
	parts := strings.Split(meta.Platform, "/")
	if len(parts) > 0 {
		img.Os = parts[0]
	}
	if len(parts) > 1 {
		img.Architecture = parts[1]
	}
	if len(parts) > 2 {
		img.Variant = parts[2]
	}

	// Not every engine knows of healthchecks, and an image needn't have one,
	// so this is separate and best-effort.
	var hc struct {
		Node struct {
			DockerHealthcheck *healthcheckMeta `json:"dockerHealthcheck"`
		} `json:"node"`
	}
	if err := d.opts.Client.Do(ctx, &dagger.Request{
		Query: `query($id: ID!) { node(id: $id) { ... on Container {
			dockerHealthcheck { args shell interval timeout startPeriod startInterval retries }
		} } }`,
		Variables: map[string]any{"id": ctrID},
	}, &dagger.Response{Data: &hc}); err == nil && hc.Node.DockerHealthcheck != nil && len(hc.Node.DockerHealthcheck.Args) > 0 {
		h := hc.Node.DockerHealthcheck
		test := append([]string{"CMD"}, h.Args...)
		if h.Shell {
			test = []string{"CMD-SHELL", strings.Join(h.Args, " ")}
		}
		img.Config.Healthcheck = &container.HealthConfig{
			Test:          test,
			Interval:      parseDuration(h.Interval),
			Timeout:       parseDuration(h.Timeout),
			StartPeriod:   parseDuration(h.StartPeriod),
			StartInterval: parseDuration(h.StartInterval),
			Retries:       h.Retries,
		}
	}

	return img, nil
}

// registryAuth decodes the credential that clients send in X-Registry-Auth.
func registryAuth(r *http.Request) *registry.AuthConfig {
	auth, err := authconfig.Decode(r.Header.Get(registry.AuthHeader))
	if err != nil {
		return nil
	}
	if auth.Username == "" && auth.Auth != "" {
		if decoded, err := base64.StdEncoding.DecodeString(auth.Auth); err == nil {
			auth.Username, auth.Password, _ = strings.Cut(string(decoded), ":")
		}
	}
	if auth.Username == "" && auth.Password == "" {
		return nil
	}
	return auth
}

func (d *Daemon) withAuth(ctr *core.Container, r reference.Named, auth *registry.AuthConfig) *core.Container {
	if auth == nil {
		return ctr
	}
	host := registryHost(reference.Domain(r))
	if auth.ServerAddress != "" && registryHost(auth.ServerAddress) != host {
		// The credential is for another registry.
		return ctr
	}
	sum := sha256.Sum256([]byte(host + "\x00" + auth.Username + "\x00" + auth.Password))
	secret := d.dag.SetSecret("dogger-registry-"+hex.EncodeToString(sum[:8]), auth.Password)
	return ctr.WithRegistryAuth(host, auth.Username, secret)
}

// jsonStream writes a stream of JSONMessages, as pulls, pushes, builds and
// loads respond with.
type jsonStream struct {
	w       http.ResponseWriter
	started bool
}

func (s *jsonStream) start() {
	if !s.started {
		s.w.Header().Set("Content-Type", "application/json")
		s.w.WriteHeader(http.StatusOK)
		s.started = true
	}
}

// streamMessage is a message in a JSON stream, with the top-level "error" that
// clients older than jsonstream.Message's read errors from.
type streamMessage struct {
	jsonstream.Message
	ErrorMessage string `json:"error,omitempty"`
}

func (s *jsonStream) send(m jsonstream.Message) {
	s.start()
	sm := streamMessage{Message: m}
	if m.Error != nil {
		sm.ErrorMessage = m.Error.Message
	}
	_ = jsonEncode(s.w, sm)
	flush(s.w)
}

func (s *jsonStream) status(format string, args ...any) {
	s.send(jsonstream.Message{Status: fmt.Sprintf(format, args...)})
}

func (s *jsonStream) stream(format string, args ...any) {
	s.send(jsonstream.Message{Stream: fmt.Sprintf(format, args...)})
}

func (s *jsonStream) aux(v any) {
	b, _ := json.Marshal(v)
	aux := json.RawMessage(b)
	s.send(jsonstream.Message{Aux: &aux})
}

// fail reports err in the stream, or returns it if the stream hasn't started.
func (s *jsonStream) fail(err error) error {
	if !s.started {
		return err
	}
	s.send(jsonstream.Message{Error: &jsonstream.Error{Message: err.Error()}})
	return nil
}

func (d *Daemon) pull(ctx context.Context, r reference.Named, platform string, auth *registry.AuthConfig) (*Image, error) {
	ctr := d.dag.Container(core.ContainerOpts{Platform: core.Platform(platform)})
	ctr = d.withAuth(ctr, r, auth).From(r.String())

	imageRef, err := ctr.ImageRef(ctx)
	if err != nil {
		return nil, err
	}
	_, digest, _ := strings.Cut(imageRef, "@")

	img, err := d.newImage(ctx, digest, ctr)
	if err != nil {
		return nil, err
	}
	if digest != "" {
		img.RepoDigests = []string{r.Name() + "@" + digest}
	}
	var tags []string
	if tag := tagOf(r); tag != "" {
		tagged, err := reference.WithTag(reference.TrimNamed(r), tag)
		if err != nil {
			return nil, err
		}
		tags = append(tags, tagged.String())
	}
	return d.registerImage(img, tags...), nil
}

func (d *Daemon) imageCreate(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	if q.Get("fromSrc") != "" {
		return errNotImplemented("importing images from a tarball (use `docker load`)")
	}
	from := q.Get("fromImage")
	if from == "" {
		return errBadRequest("fromImage is required")
	}
	if tag := q.Get("tag"); tag != "" {
		if strings.HasPrefix(tag, "sha256:") {
			from += "@" + tag
		} else {
			from += ":" + tag
		}
	}
	rf, err := parseRef(from)
	if err != nil {
		return errBadRequest("%s", err)
	}

	s := &jsonStream{w: w}
	id := tagOf(rf)
	if id == "" {
		id = digestOf(rf)
	}
	s.send(jsonstream.Message{Status: "Pulling from " + reference.Path(rf), ID: id})

	img, err := d.pull(r.Context(), rf, q.Get("platform"), registryAuth(r))
	if err != nil {
		return s.fail(errNotFound("pull access denied or manifest unknown for %s: %s", familiar(rf.String()), err))
	}

	if len(img.RepoDigests) > 0 {
		_, digest, _ := strings.Cut(img.RepoDigests[0], "@")
		s.status("Digest: %s", digest)
	}
	s.status("Status: Downloaded newer image for %s", familiar(rf.String()))
	d.event("image", "pull", familiar(rf.String()), map[string]string{"name": familiar(rf.String())})
	return nil
}

func (d *Daemon) imageInspectData(img *Image) *image.InspectResponse {
	d.mu.Lock()
	defer d.mu.Unlock()
	cfg := img.Config
	return &image.InspectResponse{
		ID:           img.ID,
		RepoTags:     img.familiarTags(),
		RepoDigests:  img.familiarDigests(),
		Created:      formatTime(img.Created),
		Config:       &cfg,
		Architecture: img.Architecture,
		Variant:      img.Variant,
		Os:           img.Os,
		GraphDriver:  &storage.DriverData{Name: "dagger", Data: map[string]string{}},
		RootFS:       image.RootFS{Type: "layers"},
	}
}

func (d *Daemon) imageGetRoutes(w http.ResponseWriter, r *http.Request) error {
	name := r.PathValue("name")
	if n, ok := strings.CutSuffix(name, "/json"); ok {
		img, err := d.lookupImage(n)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, d.imageInspectData(img))
		return nil
	}
	if n, ok := strings.CutSuffix(name, "/history"); ok {
		img, err := d.lookupImage(n)
		if err != nil {
			return err
		}
		d.mu.Lock()
		item := image.HistoryResponseItem{ID: img.ID, Created: img.Created.Unix(), CreatedBy: "dagger", Tags: img.familiarTags()}
		d.mu.Unlock()
		writeJSON(w, http.StatusOK, []image.HistoryResponseItem{item})
		return nil
	}
	if n, ok := strings.CutSuffix(name, "/get"); ok {
		return d.saveImages(w, r, []string{n})
	}
	return errNotFound("page not found")
}

func (d *Daemon) imagePostRoutes(w http.ResponseWriter, r *http.Request) error {
	name := r.PathValue("name")
	if n, ok := strings.CutSuffix(name, "/push"); ok {
		return d.imagePush(w, r, n)
	}
	if n, ok := strings.CutSuffix(name, "/tag"); ok {
		return d.imageTag(w, r, n)
	}
	return errNotFound("page not found")
}

func (d *Daemon) imageTag(w http.ResponseWriter, r *http.Request, name string) error {
	img, err := d.lookupImage(name)
	if err != nil {
		return err
	}
	repo := r.URL.Query().Get("repo")
	if repo == "" {
		return errBadRequest("repo is required")
	}
	target := repo
	if tag := r.URL.Query().Get("tag"); tag != "" {
		target += ":" + tag
	}
	rf, err := parseRef(target)
	if err != nil {
		return errBadRequest("%s", err)
	}
	if digestOf(rf) != "" {
		return errBadRequest("refusing to create a tag with a digest reference")
	}
	d.mu.Lock()
	d.tagLocked(img, rf.String())
	d.mu.Unlock()
	d.event("image", "tag", img.ID, map[string]string{"name": familiar(rf.String())})
	w.WriteHeader(http.StatusCreated)
	return nil
}

func (d *Daemon) imagePush(w http.ResponseWriter, r *http.Request, name string) error {
	target := name
	if tag := r.URL.Query().Get("tag"); tag != "" {
		target += ":" + tag
	}
	rf, err := parseRef(target)
	if err != nil {
		return errBadRequest("%s", err)
	}
	img, err := d.lookupImage(rf.String())
	if err != nil {
		return err
	}

	s := &jsonStream{w: w}
	s.status("The push refers to repository [%s]", rf.Name())

	ctr := d.withAuth(img.ctr, rf, registryAuth(r))
	published, err := ctr.Publish(r.Context(), rf.String())
	if err != nil {
		return s.fail(err)
	}
	_, digest, _ := strings.Cut(published, "@")

	d.mu.Lock()
	if dg := rf.Name() + "@" + digest; !slices.Contains(img.RepoDigests, dg) {
		img.RepoDigests = append(img.RepoDigests, dg)
	}
	d.mu.Unlock()

	s.status("%s: digest: %s size: 0", tagOf(rf), digest)
	s.aux(map[string]any{"Tag": tagOf(rf), "Digest": digest, "Size": 0})
	d.event("image", "push", familiar(rf.String()), map[string]string{"name": familiar(rf.String())})
	return nil
}

// containersUsing returns the containers that run the given image.
func (d *Daemon) containersUsing(img *Image) []*Container {
	var cs []*Container
	for _, c := range d.allContainers() {
		if c.ImageID == img.ID {
			cs = append(cs, c)
		}
	}
	return cs
}

func (d *Daemon) imageDelete(w http.ResponseWriter, r *http.Request) error {
	name := r.PathValue("name")
	img, err := d.lookupImage(name)
	if err != nil {
		return err
	}
	force := boolQuery(r, "force")

	d.mu.Lock()
	normalized := normalizeRef(name)
	byRef := slices.Contains(img.RepoTags, normalized)
	tagCount := len(img.RepoTags)
	d.mu.Unlock()

	items := []image.DeleteResponse{}
	if byRef && tagCount > 1 {
		// Untag only.
		d.mu.Lock()
		img.RepoTags = slices.DeleteFunc(img.RepoTags, func(t string) bool { return t == normalized })
		d.mu.Unlock()
		items = append(items, image.DeleteResponse{Untagged: familiar(normalized)})
		d.event("image", "untag", img.ID, map[string]string{"name": familiar(normalized)})
		writeJSON(w, http.StatusOK, items)
		return nil
	}

	if !byRef && tagCount > 1 && !force {
		return errConflict("conflict: unable to delete %s (must be forced) - image is referenced in multiple repositories", strings.TrimPrefix(img.ID, "sha256:")[:12])
	}
	for _, c := range d.containersUsing(img) {
		if c.running() {
			return errConflict("conflict: unable to delete %s (cannot be forced) - image is being used by running container %s", strings.TrimPrefix(img.ID, "sha256:")[:12], c.ID[:12])
		}
		if !force {
			return errConflict("conflict: unable to delete %s (must be forced) - image is being used by stopped container %s", strings.TrimPrefix(img.ID, "sha256:")[:12], c.ID[:12])
		}
	}

	d.mu.Lock()
	for _, t := range img.RepoTags {
		items = append(items, image.DeleteResponse{Untagged: familiar(t)})
	}
	for _, dg := range img.RepoDigests {
		items = append(items, image.DeleteResponse{Untagged: familiar(dg)})
	}
	delete(d.images, img.ID)
	d.mu.Unlock()
	items = append(items, image.DeleteResponse{Deleted: img.ID})
	d.event("image", "delete", img.ID, map[string]string{"name": img.ID})
	writeJSON(w, http.StatusOK, items)
	return nil
}

func (d *Daemon) imageList(w http.ResponseWriter, r *http.Request) error {
	f, err := parseFilters(r)
	if err != nil {
		return err
	}

	d.mu.Lock()
	images := make([]*Image, 0, len(d.images))
	for _, img := range d.images {
		images = append(images, img)
	}
	d.mu.Unlock()
	sort.Slice(images, func(i, j int) bool { return images[i].Created.After(images[j].Created) })

	summaries := []image.Summary{}
	for _, img := range images {
		d.mu.Lock()
		tags := img.familiarTags()
		s := image.Summary{
			ID:          img.ID,
			RepoTags:    tags,
			RepoDigests: img.familiarDigests(),
			Created:     img.Created.Unix(),
			SharedSize:  -1,
			Labels:      img.Config.Labels,
			Containers:  -1,
		}
		d.mu.Unlock()

		if dangling := f.Get("dangling"); len(dangling) > 0 {
			if (dangling[0] == "true" || dangling[0] == "1") != (len(tags) == 0) {
				continue
			}
		}
		if !f.MatchKV("label", s.Labels) {
			continue
		}
		if refs := f.Get("reference"); len(refs) > 0 {
			if !slices.ContainsFunc(refs, func(pattern string) bool {
				return slices.ContainsFunc(tags, func(t string) bool {
					repo := t
					if i := strings.LastIndex(t, ":"); i >= 0 {
						repo = t[:i]
					}
					m1, _ := path.Match(pattern, t)
					m2, _ := path.Match(pattern, repo)
					return m1 || m2
				})
			}) {
				continue
			}
		}
		summaries = append(summaries, s)
	}
	writeJSON(w, http.StatusOK, summaries)
	return nil
}

func (d *Daemon) imagePrune(w http.ResponseWriter, r *http.Request) error {
	f, err := parseFilters(r)
	if err != nil {
		return err
	}
	all := false
	if dangling := f.Get("dangling"); len(dangling) > 0 {
		all = dangling[0] == "false" || dangling[0] == "0"
	}

	d.mu.Lock()
	var candidates []*Image
	for _, img := range d.images {
		if (all || len(img.RepoTags) == 0) && f.MatchKV("label", img.Config.Labels) {
			candidates = append(candidates, img)
		}
	}
	d.mu.Unlock()

	deleted := []image.DeleteResponse{}
	for _, img := range candidates {
		if len(d.containersUsing(img)) > 0 {
			continue
		}
		d.mu.Lock()
		for _, t := range img.RepoTags {
			deleted = append(deleted, image.DeleteResponse{Untagged: familiar(t)})
		}
		delete(d.images, img.ID)
		d.mu.Unlock()
		deleted = append(deleted, image.DeleteResponse{Deleted: img.ID})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ImagesDeleted": deleted, "SpaceReclaimed": 0})
	return nil
}

// saveToFile saves the request's body to a new file in the given directory
// under dogger's data directory.
func (d *Daemon) saveToFile(r io.Reader, dir, pattern string) (string, error) {
	f, err := os.CreateTemp(filepath.Join(d.opts.DataDir, dir), pattern)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := io.Copy(f, r); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// decompress returns r decompressed if it is gzipped.
func decompress(r io.Reader) (io.Reader, error) {
	br := bufio.NewReader(r)
	magic, err := br.Peek(3)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	switch {
	case bytes.HasPrefix(magic, []byte{0x1f, 0x8b}):
		return gzip.NewReader(br)
	case bytes.HasPrefix(magic, []byte("BZh")):
		return nil, errBadRequest("dogger does not support bzip2-compressed archives")
	}
	return br, nil
}

func (d *Daemon) build(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	if q.Get("version") == "2" {
		return errBadRequest("dogger does not support BuildKit; build with DOCKER_BUILDKIT=0")
	}
	if q.Get("remote") != "" {
		return errNotImplemented("building from a remote context")
	}

	var tags []string
	for _, t := range q["t"] {
		rf, err := parseRef(t)
		if err != nil {
			return errBadRequest("%s", err)
		}
		tags = append(tags, rf.String())
	}

	opts := core.DirectoryDockerBuildOpts{
		Dockerfile: q.Get("dockerfile"),
		Target:     q.Get("target"),
		Platform:   core.Platform(q.Get("platform")),
	}
	if raw := q.Get("buildargs"); raw != "" {
		args := map[string]*string{}
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			return errBadRequest("invalid buildargs: %s", err)
		}
		names := make([]string, 0, len(args))
		for k := range args {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			if v := args[k]; v != nil {
				opts.BuildArgs = append(opts.BuildArgs, core.BuildArg{Name: k, Value: *v})
			}
		}
	}
	labels := map[string]string{}
	if raw := q.Get("labels"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &labels); err != nil {
			return errBadRequest("invalid labels: %s", err)
		}
	}

	body, err := decompress(r.Body)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp(filepath.Join(d.opts.DataDir, "contexts"), "build-*")
	if err != nil {
		return err
	}
	// Dagger may read the context again whenever it needs to rebuild the
	// image, so it is kept.
	if err := shim.ExtractTar(body, dir, true, false); err != nil {
		os.RemoveAll(dir)
		return errBadRequest("read build context: %s", err)
	}

	s := &jsonStream{w: w}
	dockerfile := opts.Dockerfile
	if dockerfile == "" {
		dockerfile = "Dockerfile"
	}
	s.stream("Building %s with Dagger\n", dockerfile)

	ctr := d.dag.Host().Directory(dir).DockerBuild(opts)
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		ctr = ctr.WithLabel(k, labels[k])
	}
	if ctr, err = ctr.Sync(r.Context()); err != nil {
		return s.fail(err)
	}

	img, err := d.newImage(r.Context(), "", ctr)
	if err != nil {
		return s.fail(err)
	}
	img = d.registerImage(img, tags...)

	s.aux(map[string]string{"ID": img.ID})
	s.stream("Successfully built %s\n", strings.TrimPrefix(img.ID, "sha256:")[:12])
	for _, t := range tags {
		s.stream("Successfully tagged %s\n", familiar(t))
	}
	d.event("image", "build", img.ID, map[string]string{"name": img.ID})
	return nil
}

func (d *Daemon) buildPrune(w http.ResponseWriter, _ *http.Request) error {
	writeJSON(w, http.StatusOK, map[string]any{"CachesDeleted": []string{}, "SpaceReclaimed": 0})
	return nil
}

func (d *Daemon) imageSave(w http.ResponseWriter, r *http.Request) error {
	return d.saveImages(w, r, r.URL.Query()["names"])
}

func (d *Daemon) saveImages(w http.ResponseWriter, r *http.Request, names []string) error {
	if len(names) == 0 {
		return errBadRequest("no images to save")
	}
	var img *Image
	var refs []string
	for _, n := range names {
		i, err := d.lookupImage(n)
		if err != nil {
			return err
		}
		if img != nil && i != img {
			return errNotImplemented("saving more than one image at a time")
		}
		img = i
		if rf, err := parseRef(n); err == nil && digestOf(rf) == "" && !strings.HasPrefix(n, "sha256:") {
			refs = append(refs, rf.String())
		}
	}

	f, err := os.CreateTemp(filepath.Join(d.opts.DataDir, "tmp"), "save-*.tar")
	if err != nil {
		return err
	}
	f.Close()
	defer os.Remove(f.Name())

	if _, err := img.ctr.AsTarball().Export(r.Context(), f.Name()); err != nil {
		return err
	}

	in, err := os.Open(f.Name())
	if err != nil {
		return err
	}
	defer in.Close()

	w.Header().Set("Content-Type", "application/x-tar")
	w.WriteHeader(http.StatusOK)
	if err := nameTarball(w, in, refs); err != nil {
		d.log.Error("save image", "err", err)
	}
	return nil
}

// nameTarball copies the OCI tarball in to out, naming its image with refs so
// that `docker load` tags it.
func nameTarball(out io.Writer, in io.Reader, refs []string) error {
	tr := tar.NewReader(in)
	tw := tar.NewWriter(out)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}

		var content []byte
		switch path.Clean(hdr.Name) {
		case "index.json":
			if len(refs) == 0 {
				break
			}
			var index map[string]any
			b, err := io.ReadAll(tr)
			if err != nil {
				return err
			}
			if err := json.Unmarshal(b, &index); err != nil {
				content = b
				break
			}
			if manifests, ok := index["manifests"].([]any); ok && len(manifests) > 0 {
				var named []any
				for _, m := range manifests {
					desc, ok := m.(map[string]any)
					if !ok {
						continue
					}
					for _, rf := range refs {
						copied := map[string]any{}
						for k, v := range desc {
							copied[k] = v
						}
						annotations := map[string]any{}
						if a, ok := desc["annotations"].(map[string]any); ok {
							for k, v := range a {
								annotations[k] = v
							}
						}
						annotations["io.containerd.image.name"] = rf
						if parsed, err := parseRef(rf); err == nil {
							annotations["org.opencontainers.image.ref.name"] = tagOf(parsed)
						}
						copied["annotations"] = annotations
						named = append(named, copied)
					}
				}
				index["manifests"] = named
			}
			content, _ = json.Marshal(index)
		case "manifest.json":
			if len(refs) == 0 {
				break
			}
			var manifest []map[string]any
			b, err := io.ReadAll(tr)
			if err != nil {
				return err
			}
			if err := json.Unmarshal(b, &manifest); err != nil {
				content = b
				break
			}
			var tags []any
			for _, rf := range refs {
				tags = append(tags, familiar(rf))
			}
			for _, m := range manifest {
				m["RepoTags"] = tags
			}
			content, _ = json.Marshal(manifest)
		}

		if content != nil {
			hdr.Size = int64(len(content))
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			if _, err := tw.Write(content); err != nil {
				return err
			}
			continue
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if _, err := io.Copy(tw, tr); err != nil {
			return err
		}
	}
	return tw.Close()
}

// tarballNames returns the names of the images in a tarball that `docker
// save` or Dagger wrote.
func tarballNames(p string) ([]string, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var names []string
	add := func(n string) {
		if n == "" {
			return
		}
		if rf, err := parseRef(n); err == nil {
			n = rf.String()
		}
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}

	tr := tar.NewReader(f)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		switch path.Clean(hdr.Name) {
		case "manifest.json":
			var manifest []struct{ RepoTags []string }
			if err := json.NewDecoder(tr).Decode(&manifest); err == nil {
				for _, m := range manifest {
					for _, t := range m.RepoTags {
						add(t)
					}
				}
			}
		case "index.json":
			var index struct {
				Manifests []struct {
					Annotations map[string]string `json:"annotations"`
				} `json:"manifests"`
			}
			if err := json.NewDecoder(tr).Decode(&index); err == nil {
				for _, m := range index.Manifests {
					add(m.Annotations["io.containerd.image.name"])
				}
			}
		}
	}
	return names, nil
}

func (d *Daemon) imageLoad(w http.ResponseWriter, r *http.Request) error {
	body, err := decompress(r.Body)
	if err != nil {
		return err
	}
	// Dagger may read the tarball again, so it is kept.
	p, err := d.saveToFile(body, "images", "load-*.tar")
	if err != nil {
		return err
	}
	names, err := tarballNames(p)
	if err != nil {
		return errBadRequest("read image tarball: %s", err)
	}

	s := &jsonStream{w: w}
	file := d.dag.Host().File(p)

	load := func(ctr *core.Container, tags ...string) error {
		ctr, err := ctr.Sync(r.Context())
		if err != nil {
			return err
		}
		img, err := d.newImage(r.Context(), "", ctr)
		if err != nil {
			return err
		}
		img = d.registerImage(img, tags...)
		if len(tags) == 0 {
			s.stream("Loaded image ID: %s\n", img.ID)
		}
		for _, t := range tags {
			s.stream("Loaded image: %s\n", familiar(t))
			d.event("image", "load", img.ID, map[string]string{"name": familiar(t)})
		}
		return nil
	}

	switch len(names) {
	case 0:
		err = load(d.dag.Container().Import(file))
	case 1:
		err = load(d.dag.Container().Import(file), names...)
	default:
		for _, n := range names {
			err = load(d.dag.Container().Import(file, core.ContainerImportOpts{Tag: n}), n)
			if err != nil {
				break
			}
		}
	}
	if err != nil {
		return s.fail(err)
	}
	return nil
}
