package harness

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"

	lanepkg "github.com/truvity/gemaal/pkg/lane"
)

// The hosts of a lane.
//
// A lane has a host one DNS label under a wildcard its product already
// serves: <lane>.<installs domain>. The installation publishes the
// domains in a ConfigMap of its own test namespace, so a client does not
// carry them: LanesConfigMap holds LanesConfigKey, a small YAML document
// of hosts by role (each with the {lane} placeholder) and of the gate in
// front of them.

// LanesConfigMap is the ConfigMap, in the installation's test namespace,
// that publishes the lane hosts and the gate.
const LanesConfigMap = "gemaal-lanes"

// LanesConfigKey is the key of LanesConfigMap that holds the document.
const LanesConfigKey = "lanes.yaml"

// LanePlaceholder stands for the lane in a host template.
const LanePlaceholder = "{lane}"

// DefaultRole is the role `url` and `open` use when none is named: the
// product's own application.
const DefaultRole = "app"

// DefaultGateHeader is the header a gate token travels in when the
// installation does not name one. A dedicated header such as
// X-Gate-Authorization is only what an installation chooses to publish.
const DefaultGateHeader = "Authorization"

// LaneGate is the gate in front of the lane hosts.
type LaneGate struct {
	// Issuer and Audience identify the token the gate accepts.
	Issuer   string `yaml:"issuer"`
	Audience string `yaml:"audience"`

	// Header carries the token; DefaultGateHeader when empty.
	Header string `yaml:"header"`

	// AnonymousRoles are the roles the gate lets through without a token.
	AnonymousRoles []string `yaml:"anonymous_roles"`
}

// LaneHosts is the parsed LanesConfigKey.
type LaneHosts struct {
	// Hosts maps a role ("app", "api", ...) to its host template, e.g.
	// "{lane}.shop.example.com".
	Hosts map[string]string `yaml:"hosts"`

	Gate LaneGate `yaml:"gate"`
}

// LaneHost is the host of a lane under an installs domain.
func LaneHost(lane, domain string) (string, error) {
	if err := ValidateLane(lane); err != nil {
		return "", err
	}

	if err := lanepkg.ValidateInstallsDomain(domain); err != nil {
		return "", err
	}

	return lane + "." + domain, nil
}

// ParseLaneHosts parses and validates a LanesConfigKey document. Unknown
// keys are ignored: the installation may grow the document before every
// client knows the new fields.
func ParseLaneHosts(raw []byte) (*LaneHosts, error) {
	var h LaneHosts

	if err := yaml.NewDecoder(bytes.NewReader(raw)).Decode(&h); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse %s: %w", LanesConfigKey, err)
	}

	if len(h.Hosts) == 0 {
		return nil, fmt.Errorf("%s names no host", LanesConfigKey)
	}

	for role, tmpl := range h.Hosts {
		if strings.Count(tmpl, LanePlaceholder) != 1 || !strings.HasPrefix(tmpl, LanePlaceholder+".") {
			return nil, fmt.Errorf("%s: host %q of role %q must be %s.<domain>", LanesConfigKey, tmpl, role, LanePlaceholder)
		}

		if err := lanepkg.ValidateInstallsDomain(strings.TrimPrefix(tmpl, LanePlaceholder+".")); err != nil {
			return nil, fmt.Errorf("%s: role %q: %w", LanesConfigKey, role, err)
		}
	}

	return &h, nil
}

// Roles returns the role names, sorted.
func (h *LaneHosts) Roles() []string {
	roles := make([]string, 0, len(h.Hosts))
	for r := range h.Hosts {
		roles = append(roles, r)
	}

	sort.Strings(roles)

	return roles
}

// Host returns the host of a role for a lane. An empty role means
// DefaultRole, or the only role when there is just one.
func (h *LaneHosts) Host(role, lane string) (string, error) {
	if err := ValidateLane(lane); err != nil {
		return "", err
	}

	if role == "" {
		if _, ok := h.Hosts[DefaultRole]; ok {
			role = DefaultRole
		} else if len(h.Hosts) == 1 {
			role = h.Roles()[0]
		}
	}

	tmpl, ok := h.Hosts[role]
	if !ok {
		return "", fmt.Errorf("no host for role %q: the installation publishes %s", role, strings.Join(h.Roles(), ", "))
	}

	return strings.Replace(tmpl, LanePlaceholder, lane, 1), nil
}

// Anonymous reports whether the gate lets the role through without a token.
func (h *LaneHosts) Anonymous(role string) bool {
	for _, r := range h.Gate.AnonymousRoles {
		if r == role {
			return true
		}
	}

	return false
}

// GateHeader is the header the gate reads, DefaultGateHeader when unset.
func (h *LaneHosts) GateHeader() string {
	if h.Gate.Header != "" {
		return h.Gate.Header
	}

	return DefaultGateHeader
}

// LaneHosts reads LanesConfigMap from the installation's test namespace:
// one kubectl get, read-only. A missing ConfigMap is a named error and
// never a guessed host.
func (c *Cluster) LaneHosts(ctx context.Context, namespace string) (*LaneHosts, error) {
	if err := validName(namespace, "namespace", MaxNamespaceLen); err != nil {
		return nil, err
	}

	out, err := c.runner().Output(ctx, c.kubectlArgs("get", "configmap", LanesConfigMap, "-n", namespace,
		"-o", `jsonpath={.data.lanes\.yaml}`)...)
	if err != nil {
		if isNotFound(err) {
			return nil, fmt.Errorf("no ConfigMap %s in namespace %s: the installation does not publish its lane hosts "+
				"(name the domain with --installs-domain or installsDomain in gemaal.yaml): %w", LanesConfigMap, namespace, err)
		}

		return nil, fmt.Errorf("read ConfigMap %s in %s: %w", LanesConfigMap, namespace, err)
	}

	if strings.TrimSpace(out) == "" {
		return nil, fmt.Errorf("ConfigMap %s in %s has no %s", LanesConfigMap, namespace, LanesConfigKey)
	}

	h, err := ParseLaneHosts([]byte(out))
	if err != nil {
		return nil, fmt.Errorf("ConfigMap %s in %s: %w", LanesConfigMap, namespace, err)
	}

	return h, nil
}
