package app

import (
	"context"
	"fmt"
	"maps"
	"net"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/remote"
)

// Public (egress) addresses in a cluster.
//
// Each node reports its Default outbound address and the measured address
// for each enabled managed proxy route. This keeps a service-specific proxy
// address from appearing as the node's shared address. The status warning
// compares effective Debrid addresses, falling back to Default when Debrid
// does not use a managed route. Legacy nodes retain their unclassified IP.

// egressInterval is how often a node re-detects its public address.
const egressInterval = 10 * time.Minute

// egressIP caches this node's Default and per-route public addresses for
// heartbeats, which must not wait on the network.
type egressIP struct {
	mu        sync.Mutex
	gen       uint64
	policyKey string
	legacy    string
	ip        string
	routes    map[string]string
	wake      chan struct{}
}

func (e *egressIP) wakeCh() <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.wake == nil {
		e.wake = make(chan struct{}, 1)
	}
	return e.wake
}

func (e *egressIP) generation() uint64 {
	if e == nil {
		return 0
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.gen
}

func (e *egressIP) snapshot() (string, string, map[string]string) {
	if e == nil {
		return "", "", nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.legacy, e.ip, maps.Clone(e.routes)
}

func (e *egressIP) setSnapshot(gen uint64, legacy, ip string, routes map[string]string) bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.gen != gen {
		return false
	}
	e.legacy = legacy
	e.ip = ip
	e.routes = maps.Clone(routes)
	return true
}

// updatePolicyKey invalidates cached addresses and wakes runEgress only when
// the effective outbound routing key changes after initialization.
func (e *egressIP) updatePolicyKey(key string) bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	if e.policyKey == key {
		e.mu.Unlock()
		return false
	}
	first := e.policyKey == ""
	e.policyKey = key
	if first {
		e.mu.Unlock()
		return false
	}
	e.gen++
	e.legacy = ""
	e.ip = ""
	e.routes = nil
	wake := e.wake
	if wake == nil {
		wake = make(chan struct{}, 1)
		e.wake = wake
	}
	e.mu.Unlock()
	select {
	case wake <- struct{}{}:
	default:
	}
	return true
}

func legacyEgressIP(direct string, routes map[string]string) string {
	for _, name := range []string{"indexers", "stremio", "livetv", "debrid", "usenet"} {
		if ip, ok := routes[name]; ok {
			return ip
		}
	}
	return direct
}

// detectEgress finds the public address for one outbound capability ("" when
// the lookup fails).
func (a *App) detectEgress(ctx context.Context, wan interface {
	Detect(context.Context) (net.IP, error)
}) string {
	if wan == nil {
		return ""
	}
	ip, err := wan.Detect(ctx)
	if err != nil {
		a.log.Debug("cluster: detect source address", "err", err)
		return ""
	}
	return ip.String()
}

// runEgress refreshes this node's Default and enabled managed-route addresses
// concurrently (clustered only).
func (a *App) runEgress(ctx context.Context) {
	if !a.clustered() {
		return
	}
	log := a.log.With("component", "cluster")
	wake := a.egress.wakeCh()
	t := time.NewTicker(egressInterval)
	defer t.Stop()
	for {
		// Coalesce any wake signal queued before this probe cycle starts.
		select {
		case <-wake:
		default:
		}
		gen := a.egress.generation()
		dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		policy := egress.Current()
		type result struct {
			route string
			ip    string
		}
		probes := egressProbeRoutes(policy)
		results := make(chan result, len(probes)+1)
		var wg sync.WaitGroup
		probe := func(route string, capability egress.Capability) {
			defer wg.Done()
			wan := remote.NewWANDetector(policy.ProbeClient(capability, 10*time.Second), log)
			results <- result{route: route, ip: a.detectEgress(dctx, wan)}
		}
		wg.Add(len(probes) + 1)
		go probe("default", egress.CapDirect)
		for _, route := range probes {
			go probe(route.name, route.capability)
		}
		go func() {
			wg.Wait()
			close(results)
		}()
		direct := ""
		routes := make(map[string]string)
		for result := range results {
			if result.route == "default" {
				direct = result.ip
			} else {
				// Keep configured routes visible when their probe fails.
				routes[result.route] = result.ip
			}
		}
		cancel()
		if ctx.Err() != nil {
			return
		}
		if !a.egress.setSnapshot(gen, legacyEgressIP(direct, routes), direct, routes) {
			// Policy changed while probing; re-probe immediately.
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-t.C:
		}
	}
}

type egressProbeRoute struct {
	name       string
	capability egress.Capability
}

func egressProbeRoutes(p egress.Policy) []egressProbeRoute {
	routes := make([]egressProbeRoute, 0, 8)
	for _, r := range []egressProbeRoute{
		{"indexers", egress.CapIndexers},
		{"stremio", egress.CapStremio},
		{"livetv", egress.CapLiveTV},
		{"debrid", egress.CapDebrid},
		{"usenet", egress.CapUsenet},
		{"metadata", egress.CapMetadata},
		{"extras", egress.CapExtras},
		{"plextv", egress.CapPlexTV},
	} {
		if p.RouteEnabled(r.capability) {
			routes = append(routes, r)
		}
	}
	return routes
}

// egressWarning is the owner warning for live nodes reaching the internet
// from different public addresses, "" when they agree (or are unknown).
func egressWarning(nodes []cluster.Node) string {
	byIP := map[string][]string{}
	for _, n := range nodes {
		if !n.Live || !n.Caps.Roles.Has(config.RoleSource) {
			continue
		}
		ip, routed := n.Caps.EgressRoutes["debrid"]
		if !routed {
			ip = n.Caps.EgressDirectIP
		}
		if ip == "" {
			continue
		}
		name := n.Name
		if name == "" {
			name = n.ID
		}
		byIP[ip] = append(byIP[ip], name)
	}
	if len(byIP) < 2 {
		return ""
	}
	ips := make([]string, 0, len(byIP))
	for ip := range byIP {
		ips = append(ips, ip)
	}
	sort.Strings(ips)
	parts := make([]string, 0, len(ips))
	for _, ip := range ips {
		names := slices.Sorted(slices.Values(byIP[ip]))
		parts = append(parts, fmt.Sprintf("%s: %s", ip, strings.Join(names, ", ")))
	}
	return "nodes use different public addresses for debrid (" + strings.Join(parts, "; ") +
		"); a debrid account can be limited when it is used from more than one address"
}

// noteEgress logs the egress warning on the leader when it changes.
func (a *App) noteEgress(nodes []cluster.Node, last *string) {
	if !a.cluster.IsLeader() {
		*last = ""
		return
	}
	w := egressWarning(nodes)
	if w == *last {
		return
	}
	switch {
	case w != "":
		a.log.Warn("cluster: " + w)
	case *last != "":
		a.log.Info("cluster: nodes now reach the internet from one public address")
	}
	*last = w
}
