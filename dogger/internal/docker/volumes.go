package docker

import (
	"fmt"
	"net/http"
	"sort"
	"time"

	"github.com/moby/moby/api/types/volume"
)

// VolumeRecord is a Docker volume, kept in a Dagger cache volume.
type VolumeRecord struct {
	Name    string
	Created time.Time
	Labels  map[string]string
	Options map[string]string
	// generation changes when the volume is removed, so that a volume made
	// again with the same name starts empty.
	generation int
}

func (v *VolumeRecord) cacheKey(instance string) string {
	return fmt.Sprintf("dogger-%s-%s-%d", instance, v.Name, v.generation)
}

func (v *VolumeRecord) api() *volume.Volume {
	labels := v.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	options := v.Options
	if options == nil {
		options = map[string]string{}
	}
	return &volume.Volume{
		Name:       v.Name,
		Driver:     "local",
		Mountpoint: "/var/lib/docker/volumes/" + v.Name + "/_data",
		CreatedAt:  formatTime(v.Created),
		Labels:     labels,
		Scope:      "local",
		Options:    options,
	}
}

// volumeGenerations remembers each removed volume's last generation.
var volumeGenerations = map[string]int{}

// volume returns the named volume, making it if it doesn't exist.
func (d *Daemon) volume(name string, req *volume.CreateRequest) *VolumeRecord {
	d.mu.Lock()
	defer d.mu.Unlock()
	if v, ok := d.volumes[name]; ok {
		return v
	}
	v := &VolumeRecord{Name: name, Created: time.Now().UTC(), generation: volumeGenerations[name]}
	if req != nil {
		v.Labels = req.Labels
		v.Options = req.DriverOpts
	}
	d.volumes[name] = v
	go d.event("volume", "create", name, map[string]string{"driver": "local"})
	return v
}

func (d *Daemon) volumeList(w http.ResponseWriter, r *http.Request) error {
	f, err := parseFilters(r)
	if err != nil {
		return err
	}
	d.mu.Lock()
	res := volume.ListResponse{Volumes: []volume.Volume{}, Warnings: []string{doggerWarning}}
	for _, v := range d.volumes {
		if names := f.Get("name"); len(names) > 0 && !containsFunc(names, func(n string) bool { return n == v.Name }) {
			continue
		}
		if !f.MatchKV("label", v.Labels) {
			continue
		}
		res.Volumes = append(res.Volumes, *v.api())
	}
	d.mu.Unlock()
	sort.Slice(res.Volumes, func(i, j int) bool { return res.Volumes[i].Name < res.Volumes[j].Name })
	writeJSON(w, http.StatusOK, res)
	return nil
}

func (d *Daemon) volumeCreate(w http.ResponseWriter, r *http.Request) error {
	var req volume.CreateRequest
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	if req.Driver != "" && req.Driver != "local" {
		return errBadRequest("dogger only supports the local volume driver")
	}
	if req.Name == "" {
		req.Name = newID()
	}
	v := d.volume(req.Name, &req)
	d.mu.Lock()
	defer d.mu.Unlock()
	writeJSON(w, http.StatusCreated, v.api())
	return nil
}

func (d *Daemon) volumeInspect(w http.ResponseWriter, r *http.Request) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	v, ok := d.volumes[r.PathValue("name")]
	if !ok {
		return errNotFound("get %s: no such volume", r.PathValue("name"))
	}
	writeJSON(w, http.StatusOK, v.api())
	return nil
}

func (d *Daemon) volumeInUse(name string) bool {
	for _, c := range d.allContainers() {
		for _, m := range d.mounts(c) {
			if m.Type == "volume" && m.Source == name {
				return true
			}
		}
	}
	return false
}

func (d *Daemon) removeVolume(name string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if v, ok := d.volumes[name]; ok {
		volumeGenerations[name] = v.generation + 1
		delete(d.volumes, name)
	}
}

func (d *Daemon) volumeDelete(w http.ResponseWriter, r *http.Request) error {
	name := r.PathValue("name")
	d.mu.Lock()
	_, ok := d.volumes[name]
	d.mu.Unlock()
	if !ok {
		if boolQuery(r, "force") {
			w.WriteHeader(http.StatusNoContent)
			return nil
		}
		return errNotFound("get %s: no such volume", name)
	}
	if d.volumeInUse(name) {
		return errConflict("remove %s: volume is in use", name)
	}
	d.removeVolume(name)
	d.event("volume", "destroy", name, map[string]string{"driver": "local"})
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (d *Daemon) volumePrune(w http.ResponseWriter, r *http.Request) error {
	f, err := parseFilters(r)
	if err != nil {
		return err
	}
	d.mu.Lock()
	var names []string
	for name, v := range d.volumes {
		if f.MatchKV("label", v.Labels) {
			names = append(names, name)
		}
	}
	d.mu.Unlock()

	deleted := []string{}
	for _, name := range names {
		if d.volumeInUse(name) {
			continue
		}
		d.removeVolume(name)
		deleted = append(deleted, name)
	}
	writeJSON(w, http.StatusOK, map[string]any{"VolumesDeleted": deleted, "SpaceReclaimed": 0})
	return nil
}
