package docker

import (
	"net/http"
	"net/netip"
	"sort"
	"strings"
	"time"

	"github.com/moby/moby/api/types/network"
)

// Network is a Docker network. Every container that dogger runs can reach
// every other by name, as they are Dagger services in the same session, so
// networks only scope aliases.
type Network struct {
	ID         string
	Name       string
	Driver     string
	Created    time.Time
	Internal   bool
	Attachable bool
	EnableIPv6 bool
	IPAM       network.IPAM
	Options    map[string]string
	Labels     map[string]string
	builtin    bool
}

func (d *Daemon) lookupNetworkLocked(s string) (*Network, error) {
	if n, ok := d.networks[s]; ok {
		return n, nil
	}
	for _, n := range d.networks {
		if n.Name == s {
			return n, nil
		}
	}
	var match *Network
	if s != "" {
		for id, n := range d.networks {
			if strings.HasPrefix(id, s) {
				if match != nil {
					return nil, errBadRequest("network %s is ambiguous", s)
				}
				match = n
			}
		}
	}
	if match == nil {
		return nil, errNotFound("network %s not found", s)
	}
	return match, nil
}

func (d *Daemon) lookupNetwork(s string) (*Network, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lookupNetworkLocked(s)
}

func (d *Daemon) networkResource(n *Network) *network.Inspect {
	res := &network.Inspect{
		Network: network.Network{
			Name:       n.Name,
			ID:         n.ID,
			Created:    n.Created.UTC(),
			Scope:      "local",
			Driver:     n.Driver,
			EnableIPv4: true,
			EnableIPv6: n.EnableIPv6,
			IPAM:       n.IPAM,
			Internal:   n.Internal,
			Attachable: n.Attachable,
			Options:    n.Options,
			Labels:     n.Labels,
		},
		Containers: map[string]network.EndpointResource{},
	}
	if res.IPAM.Driver == "" {
		res.IPAM.Driver = "default"
	}
	if res.IPAM.Config == nil {
		res.IPAM.Config = []network.IPAMConfig{}
	}
	if res.Options == nil {
		res.Options = map[string]string{}
	}
	if res.Labels == nil {
		res.Labels = map[string]string{}
	}
	for _, c := range d.allContainers() {
		c.mu.Lock()
		_, ok := c.networks[n.ID]
		running, ip, name := c.status == statusRunning, c.ip, c.name
		c.mu.Unlock()
		if ok && running {
			nc := network.EndpointResource{Name: name, EndpointID: c.ID}
			if addr, err := netip.ParseAddr(ip); err == nil {
				nc.IPv4Address = netip.PrefixFrom(addr, 16)
			}
			res.Containers[c.ID] = nc
		}
	}
	return res
}

func (d *Daemon) allNetworks() []*Network {
	d.mu.Lock()
	defer d.mu.Unlock()
	ns := make([]*Network, 0, len(d.networks))
	for _, n := range d.networks {
		ns = append(ns, n)
	}
	sort.Slice(ns, func(i, j int) bool { return ns[i].Name < ns[j].Name })
	return ns
}

func (d *Daemon) networkList(w http.ResponseWriter, r *http.Request) error {
	f, err := parseFilters(r)
	if err != nil {
		return err
	}
	res := []*network.Inspect{}
	for _, n := range d.allNetworks() {
		if names := f.Get("name"); len(names) > 0 && !containsFunc(names, func(v string) bool { return strings.Contains(n.Name, v) }) {
			continue
		}
		if ids := f.Get("id"); len(ids) > 0 && !containsFunc(ids, func(v string) bool { return strings.HasPrefix(n.ID, v) }) {
			continue
		}
		if drivers := f.Get("driver"); len(drivers) > 0 && !containsFunc(drivers, func(v string) bool { return n.Driver == v }) {
			continue
		}
		if types := f.Get("type"); len(types) > 0 && !containsFunc(types, func(v string) bool { return (v == "builtin") == n.builtin }) {
			continue
		}
		if !f.MatchKV("label", n.Labels) {
			continue
		}
		res = append(res, d.networkResource(n))
	}
	writeJSON(w, http.StatusOK, res)
	return nil
}

func containsFunc(vs []string, f func(string) bool) bool {
	for _, v := range vs {
		if f(v) {
			return true
		}
	}
	return false
}

func (d *Daemon) networkInspect(w http.ResponseWriter, r *http.Request) error {
	n, err := d.lookupNetwork(r.PathValue("id"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, d.networkResource(n))
	return nil
}

func (d *Daemon) networkCreate(w http.ResponseWriter, r *http.Request) error {
	var req network.CreateRequest
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	if req.Name == "" {
		return errBadRequest("network name is required")
	}
	driver := req.Driver
	if driver == "" {
		driver = "bridge"
	}

	d.mu.Lock()
	for _, n := range d.networks {
		if n.Name == req.Name {
			d.mu.Unlock()
			return errConflict("network with name %s already exists", req.Name)
		}
	}
	n := &Network{
		ID:         newID(),
		Name:       req.Name,
		Driver:     driver,
		Created:    time.Now().UTC(),
		Internal:   req.Internal,
		Attachable: req.Attachable,
		Options:    req.Options,
		Labels:     req.Labels,
	}
	if req.EnableIPv6 != nil {
		n.EnableIPv6 = *req.EnableIPv6
	}
	if req.IPAM != nil {
		n.IPAM = *req.IPAM
	}
	d.networks[n.ID] = n
	d.mu.Unlock()

	d.event("network", "create", n.ID, map[string]string{"name": n.Name, "type": n.Driver})
	writeJSON(w, http.StatusCreated, network.CreateResponse{ID: n.ID, Warning: doggerWarning})
	return nil
}

func (d *Daemon) networkInUse(n *Network) bool {
	for _, c := range d.allContainers() {
		c.mu.Lock()
		_, ok := c.networks[n.ID]
		running := c.status == statusRunning
		c.mu.Unlock()
		if ok && running {
			return true
		}
	}
	return false
}

func (d *Daemon) networkDelete(w http.ResponseWriter, r *http.Request) error {
	n, err := d.lookupNetwork(r.PathValue("id"))
	if err != nil {
		return err
	}
	if n.builtin {
		return errorf(http.StatusForbidden, "%s is a pre-defined network and cannot be removed", n.Name)
	}
	if d.networkInUse(n) {
		return errorf(http.StatusForbidden, "error while removing network: network %s id %s has active endpoints", n.Name, n.ID)
	}
	d.mu.Lock()
	delete(d.networks, n.ID)
	d.mu.Unlock()
	d.event("network", "destroy", n.ID, map[string]string{"name": n.Name, "type": n.Driver})
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (d *Daemon) networkPrune(w http.ResponseWriter, r *http.Request) error {
	f, err := parseFilters(r)
	if err != nil {
		return err
	}
	deleted := []string{}
	for _, n := range d.allNetworks() {
		if n.builtin || d.networkInUse(n) || !f.MatchKV("label", n.Labels) {
			continue
		}
		d.mu.Lock()
		delete(d.networks, n.ID)
		d.mu.Unlock()
		deleted = append(deleted, n.Name)
	}
	writeJSON(w, http.StatusOK, map[string]any{"NetworksDeleted": deleted})
	return nil
}

func (d *Daemon) networkConnect(w http.ResponseWriter, r *http.Request) error {
	n, err := d.lookupNetwork(r.PathValue("id"))
	if err != nil {
		return err
	}
	var req network.ConnectRequest
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	c, err := d.lookupContainer(req.Container)
	if err != nil {
		return err
	}
	ep := req.EndpointConfig
	if ep == nil {
		ep = &network.EndpointSettings{}
	}
	c.mu.Lock()
	if _, ok := c.networks[n.ID]; ok {
		c.mu.Unlock()
		return errorf(http.StatusForbidden, "endpoint with name %s already exists in network %s", c.Name(), n.Name)
	}
	c.networks[n.ID] = ep
	c.mu.Unlock()
	d.event("network", "connect", n.ID, map[string]string{"name": n.Name, "container": c.ID})
	w.WriteHeader(http.StatusOK)
	return nil
}

func (d *Daemon) networkDisconnect(w http.ResponseWriter, r *http.Request) error {
	n, err := d.lookupNetwork(r.PathValue("id"))
	if err != nil {
		return err
	}
	var req network.DisconnectRequest
	if err := decodeJSON(r, &req); err != nil {
		return err
	}
	c, err := d.lookupContainer(req.Container)
	if err != nil {
		return err
	}
	c.mu.Lock()
	delete(c.networks, n.ID)
	c.mu.Unlock()
	d.event("network", "disconnect", n.ID, map[string]string{"name": n.Name, "container": c.ID})
	w.WriteHeader(http.StatusOK)
	return nil
}
