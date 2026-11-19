package svcproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"k8s.io/klog/v2"

	"github.com/reuna-labs/aix-machine-config-operator/pkg/aix"
)

// AliasManager hosts ClusterIPs on lo0 as /32 aliases. Every alias it adds is
// recorded in StateFile before it is added, and only recorded aliases are
// ever removed, so addresses someone else put on lo0 are never touched, and
// aliases left behind by a crash are cleaned up on the next start.
type AliasManager struct {
	Runner    aix.Runner
	StateFile string

	mu    sync.Mutex
	owned map[netip.Addr]bool
}

type aliasState struct {
	// Aliases are the lo0 addresses this proxy added.
	Aliases []netip.Addr `json:"aliases"`
}

func (m *AliasManager) load() error {
	if m.owned != nil {
		return nil
	}
	m.owned = map[netip.Addr]bool{}
	data, err := os.ReadFile(m.StateFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var st aliasState
	if err := json.Unmarshal(data, &st); err != nil {
		return fmt.Errorf("%s: %w", m.StateFile, err)
	}
	for _, a := range st.Aliases {
		m.owned[a] = true
	}
	return nil
}

func (m *AliasManager) save() error {
	st := aliasState{Aliases: []netip.Addr{}}
	for a := range m.owned {
		st.Aliases = append(st.Aliases, a)
	}
	slices.SortFunc(st.Aliases, netip.Addr.Compare)
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.StateFile), 0o700); err != nil {
		return err
	}
	tmp := m.StateFile + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.StateFile)
}

// Owned returns the aliases this manager has recorded.
func (m *AliasManager) Owned() ([]netip.Addr, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.load(); err != nil {
		return nil, err
	}
	var out []netip.Addr
	for a := range m.owned {
		out = append(out, a)
	}
	slices.SortFunc(out, netip.Addr.Compare)
	return out, nil
}

// Sync makes lo0 carry every address in desired and removes the aliases this
// manager added that are no longer desired. It returns the desired addresses
// that are present on lo0 afterwards. A desired address that is already on
// lo0 but was not added by this manager is used as is and never removed.
func (m *AliasManager) Sync(ctx context.Context, desired []netip.Addr) (map[netip.Addr]bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.load(); err != nil {
		return nil, err
	}
	addrs, err := aix.LoopbackAddrs(ctx, m.Runner)
	if err != nil {
		return nil, fmt.Errorf("listing lo0 addresses: %w", err)
	}
	present := map[netip.Addr]bool{}
	for _, a := range addrs {
		present[a] = true
	}
	want := map[netip.Addr]bool{}
	for _, a := range desired {
		want[a] = true
	}
	var errs []error
	dirty := false
	for a := range m.owned {
		switch {
		case want[a] && present[a]:
		case !present[a]:
			// Gone (for instance after a reboot); re-added below if desired.
			delete(m.owned, a)
			dirty = true
		default:
			if err := aix.DeleteLoopbackAlias(ctx, m.Runner, a); err != nil {
				errs = append(errs, fmt.Errorf("removing lo0 alias %s: %w", a, err))
				continue
			}
			klog.Infof("removed lo0 alias %s", a)
			delete(m.owned, a)
			dirty = true
		}
	}
	ready := map[netip.Addr]bool{}
	for a := range want {
		if present[a] {
			if !m.owned[a] {
				klog.V(4).Infof("lo0 already has %s and this proxy did not add it; using it without managing it", a)
			}
			ready[a] = true
			continue
		}
		// Record first: a crash after ifconfig must not leak an unrecorded alias.
		m.owned[a] = true
		if err := m.save(); err != nil {
			delete(m.owned, a)
			errs = append(errs, fmt.Errorf("recording lo0 alias %s: %w", a, err))
			continue
		}
		dirty = false
		if err := aix.AddLoopbackAlias(ctx, m.Runner, a); err != nil {
			delete(m.owned, a)
			dirty = true
			errs = append(errs, fmt.Errorf("adding lo0 alias %s: %w", a, err))
			continue
		}
		klog.Infof("added lo0 alias %s", a)
		ready[a] = true
	}
	if dirty {
		if err := m.save(); err != nil {
			errs = append(errs, err)
		}
	}
	return ready, errors.Join(errs...)
}
