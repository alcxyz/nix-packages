package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"nix-deploy/k8snode"
)

// inventory is schema version 1 of the deploy inventory (ADR-0006).
type inventory struct {
	OperatorHost          string
	HomeManagerUser       string
	HomeOutputPrefix      string
	KnownHosts            []string
	HomeManagerHosts      []string
	RemoteHosts           []string
	DeployAllHosts        []string
	Aliases               map[string]string
	SSHHosts              map[string]string
	SystemSSHUsers        map[string]string
	SystemRemoteSudoHosts []string
	SystemActivationModes map[string]string
	HostColors            map[string]string
	SerialGroups          []*serialGroup
	// KubernetesNodes are the hosts that are Kubernetes nodes, each named
	// like its host; nixfleet reboot gives them the node gates (ADR-0010).
	KubernetesNodes []string
	// KubernetesContext is the kubeconfig context of their cluster; empty
	// uses the current context, or says that there is no cluster when
	// KubernetesNodes is empty too.
	KubernetesContext string
	// KubernetesCorePriorityClass marks the cluster's core services: nixfleet
	// reboot counts their single-instance Pods per node and reboots nodes
	// that hold fewer of them first. Empty counts none.
	KubernetesCorePriorityClass string
	// InteractiveHosts are hosts people use at the screen; nixfleet reboot
	// runs RebootGuardCommand on them before their reboot (ADR-0010).
	InteractiveHosts   []string
	RebootGuardCommand string
	// RebootHookCommand runs on this machine at the events of a nixfleet
	// reboot that changes hosts, to quiet monitoring and announce progress
	// (ADR-0010). Empty runs none.
	RebootHookCommand string
	// BootCheck says every NixOS host checks itself after each boot and
	// leaves the result for nixfleet status and reboot.
	BootCheck bool
}

// serialGroup is a set of hosts that must not switch together, such as the
// members of a quorum cluster or the network's DNS servers. Members switch
// one at a time, each followed by the group's ready gate.
type serialGroup struct {
	Hosts        []string
	ReadyCommand string
	ReadyTimeout int
}

const defaultReadyTimeout = 600

// Names, users and prefixes become command arguments and flake attribute
// names, and endpoints become SSH destinations, so both are restricted to the
// characters the command interface needs.
var (
	safeName     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	safeEndpoint = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*$`)
	validColor   = regexp.MustCompile(`^[0-9]{1,3};[0-9]{1,3};[0-9]{1,3}$`)
	// kubernetesName is a lowercase DNS subdomain, the form of most
	// Kubernetes object names.
	kubernetesName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
)

var (
	errNoSchemaVersion = errors.New("inventory is not valid JSON with a schemaVersion")
	errInvalidSchema   = errors.New("inventory does not satisfy schemaVersion 1")
)

func parseInventory(data []byte) (*inventory, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return nil, errNoSchemaVersion
	}
	version, err := schemaVersion(fields["schemaVersion"])
	if err != nil {
		return nil, err
	}
	if version != "1" {
		return nil, fmt.Errorf("unsupported inventory schemaVersion '%s' (expected 1)", version)
	}
	inv, ok := validateInventory(fields)
	if !ok {
		return nil, errInvalidSchema
	}
	return inv, nil
}

// schemaVersion renders the version the way the reference implementation
// printed it, so a string "1" passes this step and then fails validation.
func schemaVersion(raw json.RawMessage) (string, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if len(raw) == 0 || decoder.Decode(&value) != nil {
		return "", errNoSchemaVersion
	}
	switch v := value.(type) {
	case nil:
		return "", errNoSchemaVersion
	case bool:
		if !v {
			return "", errNoSchemaVersion
		}
		return "true", nil
	case string:
		return v, nil
	case json.Number:
		return v.String(), nil
	default:
		return string(raw), nil
	}
}

func validateInventory(fields map[string]json.RawMessage) (*inventory, bool) {
	inv := &inventory{}
	ok := true
	check := func(valid bool) {
		if !valid {
			ok = false
		}
	}

	var version json.Number
	check(decodeNumber(fields["schemaVersion"], &version) && version.String() == "1")

	known, valid := uniqueStrings(fields["knownHosts"])
	check(valid && len(known) > 0 && allMatch(known, safeName))
	inv.KnownHosts = known

	inv.OperatorHost, valid = safeString(fields["operatorHost"])
	check(valid && contains(known, inv.OperatorHost))
	inv.HomeManagerUser, valid = safeString(fields["homeManagerUser"])
	check(valid)
	inv.HomeOutputPrefix, valid = safeString(fields["homeOutputPrefix"])
	check(valid)

	inv.HomeManagerHosts, valid = knownList(fields["homeManagerHosts"], known)
	check(valid)
	inv.RemoteHosts, valid = knownList(fields["remoteHosts"], known)
	check(valid)
	inv.DeployAllHosts, valid = knownList(fields["deployAllHosts"], known)
	check(valid)
	inv.SystemRemoteSudoHosts, valid = knownList(fields["systemRemoteSudoHosts"], known)
	check(valid)

	inv.Aliases, valid = stringMap(fields["aliases"])
	for alias, host := range inv.Aliases {
		// An alias must not shadow a canonical name.
		valid = valid && safeName.MatchString(alias) && !contains(known, alias) && contains(known, host)
	}
	check(valid)

	inv.SSHHosts, valid = stringMap(fields["sshHosts"])
	for host, endpoint := range inv.SSHHosts {
		valid = valid && contains(known, host) && safeEndpoint.MatchString(endpoint)
	}
	check(valid)

	inv.SystemSSHUsers, valid = stringMap(fields["systemSshUsers"])
	for host, user := range inv.SystemSSHUsers {
		valid = valid && contains(known, host) && safeName.MatchString(user)
	}
	check(valid)

	inv.SystemActivationModes, valid = stringMap(fields["systemActivationModes"])
	for host, mode := range inv.SystemActivationModes {
		valid = valid && contains(known, host) && (mode == "switch" || mode == "boot")
	}
	check(valid)

	inv.HostColors = map[string]string{}
	if raw := fields["hostColors"]; !isNullOrFalse(raw) {
		inv.HostColors, valid = stringMap(raw)
		for host, color := range inv.HostColors {
			valid = valid && contains(known, host) && isColor(color)
		}
		check(valid)
	}

	if raw, present := fields["kubernetesNodes"]; present {
		inv.KubernetesNodes, valid = knownList(raw, known)
		check(valid)
	}
	if raw, present := fields["kubernetesContext"]; present {
		check(json.Unmarshal(raw, &inv.KubernetesContext) == nil && isString(raw) && k8snode.ValidContext(inv.KubernetesContext))
	}
	if raw, present := fields["interactiveHosts"]; present {
		inv.InteractiveHosts, valid = knownList(raw, known)
		check(valid)
	}
	if raw, present := fields["rebootGuardCommand"]; present {
		command := &inv.RebootGuardCommand
		check(json.Unmarshal(raw, command) == nil && isString(raw) && strings.TrimSpace(*command) != "" && !strings.ContainsAny(*command, "\n\r"))
	}
	if raw, present := fields["rebootHookCommand"]; present {
		command := &inv.RebootHookCommand
		check(json.Unmarshal(raw, command) == nil && isString(raw) && strings.TrimSpace(*command) != "" && !strings.ContainsAny(*command, "\n\r"))
	}
	// An interactive host cannot be checked without the guard.
	check(len(inv.InteractiveHosts) == 0 || inv.RebootGuardCommand != "")
	if raw, present := fields["bootCheck"]; present {
		text := strings.TrimSpace(string(raw))
		check(text == "true" || text == "false")
		inv.BootCheck = text == "true"
	}
	if raw, present := fields["kubernetesCorePriorityClass"]; present {
		name := &inv.KubernetesCorePriorityClass
		check(json.Unmarshal(raw, name) == nil && isString(raw) && len(*name) <= 253 && kubernetesName.MatchString(*name))
	}

	// serialSystemHosts, serialReadyCommand and serialReadyTimeoutSeconds
	// are shorthand for the first serial group.
	shorthand := &serialGroup{ReadyTimeout: defaultReadyTimeout}
	if raw, present := fields["serialSystemHosts"]; present {
		shorthand.Hosts, valid = knownList(raw, known)
		check(valid)
	}
	if raw, present := fields["serialReadyCommand"]; present {
		check(json.Unmarshal(raw, &shorthand.ReadyCommand) == nil && isString(raw))
	}
	if raw, present := fields["serialReadyTimeoutSeconds"]; present {
		shorthand.ReadyTimeout, valid = positiveSeconds(raw)
		check(valid)
	}
	if len(shorthand.Hosts) > 0 {
		inv.SerialGroups = append(inv.SerialGroups, shorthand)
	}
	if raw, present := fields["serialGroups"]; present {
		groups, valid := serialGroups(raw, known)
		check(valid)
		inv.SerialGroups = append(inv.SerialGroups, groups...)
	}
	// A host belongs to at most one group, so each switch has one gate.
	var grouped []string
	for _, group := range inv.SerialGroups {
		for _, host := range group.Hosts {
			check(!contains(grouped, host))
			grouped = append(grouped, host)
		}
	}

	return inv, ok
}

// serialGroups parses a list of {hosts, readyCommand, readyTimeoutSeconds}
// objects. Only hosts is required, and it must not be empty.
func serialGroups(raw json.RawMessage, known []string) ([]*serialGroup, bool) {
	if !strings.HasPrefix(strings.TrimSpace(string(raw)), "[") {
		return nil, false
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil, false
	}
	var groups []*serialGroup
	for _, item := range items {
		if !strings.HasPrefix(strings.TrimSpace(string(item)), "{") {
			return nil, false
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(item, &fields) != nil {
			return nil, false
		}
		group := &serialGroup{ReadyTimeout: defaultReadyTimeout}
		var ok bool
		for key, value := range fields {
			switch key {
			case "hosts":
				group.Hosts, ok = knownList(value, known)
				ok = ok && len(group.Hosts) > 0
			case "readyCommand":
				ok = isString(value) && json.Unmarshal(value, &group.ReadyCommand) == nil
			case "readyTimeoutSeconds":
				group.ReadyTimeout, ok = positiveSeconds(value)
			default:
				ok = false
			}
			if !ok {
				return nil, false
			}
		}
		if len(group.Hosts) == 0 {
			return nil, false
		}
		groups = append(groups, group)
	}
	return groups, true
}

func positiveSeconds(raw json.RawMessage) (int, bool) {
	var number json.Number
	if !decodeNumber(raw, &number) {
		return 0, false
	}
	seconds, err := number.Float64()
	if err != nil || seconds != math.Floor(seconds) || seconds <= 0 || seconds > math.MaxInt32 {
		return 0, false
	}
	return int(seconds), true
}

func decodeNumber(raw json.RawMessage, number *json.Number) bool {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if len(raw) == 0 || decoder.Decode(&value) != nil {
		return false
	}
	n, ok := value.(json.Number)
	if ok {
		*number = n
	}
	return ok
}

func isNullOrFalse(raw json.RawMessage) bool {
	text := strings.TrimSpace(string(raw))
	return text == "" || text == "null" || text == "false"
}

func isString(raw json.RawMessage) bool {
	return strings.HasPrefix(strings.TrimSpace(string(raw)), `"`)
}

func safeString(raw json.RawMessage) (string, bool) {
	var value string
	if !isString(raw) || json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, safeName.MatchString(value)
}

func uniqueStrings(raw json.RawMessage) ([]string, bool) {
	if !strings.HasPrefix(strings.TrimSpace(string(raw)), "[") {
		return nil, false
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil, false
	}
	values := make([]string, 0, len(items))
	for _, item := range items {
		var value string
		if !isString(item) || json.Unmarshal(item, &value) != nil || contains(values, value) {
			return nil, false
		}
		values = append(values, value)
	}
	return values, true
}

func knownList(raw json.RawMessage, known []string) ([]string, bool) {
	values, ok := uniqueStrings(raw)
	for _, value := range values {
		ok = ok && contains(known, value)
	}
	return values, ok
}

func stringMap(raw json.RawMessage) (map[string]string, bool) {
	if !strings.HasPrefix(strings.TrimSpace(string(raw)), "{") {
		return nil, false
	}
	var items map[string]json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil, false
	}
	values := make(map[string]string, len(items))
	for key, item := range items {
		var value string
		if !isString(item) || json.Unmarshal(item, &value) != nil {
			return nil, false
		}
		values[key] = value
	}
	return values, true
}

func isColor(value string) bool {
	if !validColor.MatchString(value) {
		return false
	}
	for _, part := range strings.Split(value, ";") {
		n, err := strconv.Atoi(part)
		if err != nil || n > 255 {
			return false
		}
	}
	return true
}

func allMatch(values []string, pattern *regexp.Regexp) bool {
	for _, value := range values {
		if !pattern.MatchString(value) {
			return false
		}
	}
	return true
}

func contains(values []string, value string) bool {
	for _, item := range values {
		if item == value {
			return true
		}
	}
	return false
}

func (inv *inventory) canonical(host string) string {
	if target, ok := inv.Aliases[host]; ok {
		return target
	}
	return host
}

func (inv *inventory) sshHost(host string) string {
	if endpoint, ok := inv.SSHHosts[host]; ok {
		return endpoint
	}
	return host
}

func (inv *inventory) systemUser(host string) string {
	if user, ok := inv.SystemSSHUsers[host]; ok {
		return user
	}
	return "root"
}

func (inv *inventory) systemEndpoint(host string) string {
	return inv.systemUser(host) + "@" + inv.sshHost(host)
}

func (inv *inventory) homeEndpoint(host string) string {
	return inv.HomeManagerUser + "@" + inv.sshHost(host)
}

func (inv *inventory) activationMode(host string) string {
	if mode, ok := inv.SystemActivationModes[host]; ok {
		return mode
	}
	return "switch"
}

func (inv *inventory) usesRemoteSudo(host string) bool {
	return contains(inv.SystemRemoteSudoHosts, host)
}

func (inv *inventory) usesHomeManager(host string) bool {
	return contains(inv.HomeManagerHosts, host)
}

// fleet is the hosts --all selects when run from self: deployAllHosts on the
// operator host, remoteHosts elsewhere.
func (inv *inventory) fleet(self string) []string {
	if self != inv.OperatorHost {
		return inv.RemoteHosts
	}
	return inv.DeployAllHosts
}

func (inv *inventory) isInteractive(host string) bool {
	return contains(inv.InteractiveHosts, host)
}

func (inv *inventory) isKubernetesNode(host string) bool {
	return contains(inv.KubernetesNodes, host)
}

// hasCluster reports whether the inventory names a Kubernetes cluster, by its
// nodes or its context. Without one nothing asks kubectl.
func (inv *inventory) hasCluster() bool {
	return len(inv.KubernetesNodes) > 0 || inv.KubernetesContext != ""
}

// group returns the serial group host belongs to, or nil.
func (inv *inventory) group(host string) *serialGroup {
	for _, group := range inv.SerialGroups {
		if contains(group.Hosts, host) {
			return group
		}
	}
	return nil
}
