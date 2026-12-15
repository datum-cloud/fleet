package redfish

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
)

// HTTPBootSetting is the one BIOS attribute that turns UEFI HTTP boot over
// IPv4 on, as the BMC's own attribute registry describes it.
type HTTPBootSetting struct {
	Attribute   string          `json:"attribute"`
	DisplayName string          `json:"displayName"`
	Enabled     json.RawMessage `json:"enabled"`
	Current     json.RawMessage `json:"current"`
}

// On reports whether the setting's current value is the enabled one.
func (s HTTPBootSetting) On() bool { return SameValue(s.Current, s.Enabled) }

// Why FindHTTPBootSetting finds no setting it can write.
var (
	ErrNoHTTPBootSetting         = errors.New("redfish: the BIOS attribute registry describes no IPv4 HTTP boot setting")
	ErrHTTPBootSettingAmbiguous  = errors.New("redfish: the BIOS attribute registry describes several IPv4 HTTP boot settings")
	ErrHTTPBootSettingLocked     = errors.New("redfish: the IPv4 HTTP boot setting is read-only, hidden or greyed out")
	ErrHTTPBootSettingValues     = errors.New("redfish: the IPv4 HTTP boot setting has no value that plainly means enabled")
	ErrHTTPBootSettingUnread     = errors.New("redfish: the Bios resource reports no value for the IPv4 HTTP boot setting")
	ErrHTTPBootSettingOutOfRange = errors.New("redfish: the IPv4 HTTP boot setting holds a value its registry does not allow")
)

// Words that make an attribute about something other than turning HTTP
// boot on, such as its proxy, its URI or its retries.
var httpBootExcluded = map[string]bool{
	"ipv6": true, "proxy": true, "tls": true, "timeout": true, "retry": true, "retries": true, "uri": true, "url": true,
	"dns": true, "certificate": true, "certificates": true, "address": true, "port": true, "vlan": true, "wait": true,
	"count": true, "order": true, "priority": true, "pxe": true, "iscsi": true, "redfish": true,
}

// Words in a display name that would make its enabled value turn HTTP boot
// off.
var httpBootInverted = map[string]bool{
	"skip": true, "ignore": true, "hide": true, "disable": true, "disabled": true, "block": true, "deny": true, "no": true, "not": true,
}

func words(text string) map[string]bool {
	out := map[string]bool{}
	for _, word := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		out[word] = true
	}
	return out
}

// describesHTTPBoot reports an attribute whose display name and help text
// say it is IPv4 HTTP boot support: they name HTTP and IPv4, and boot or
// support, and nothing that makes it about another part of HTTP boot, and
// its display name says nothing that inverts what enabled means.
func describesHTTPBoot(attribute BiosAttribute) bool {
	text := words(attribute.DisplayName + " " + attribute.HelpText)
	if !(text["http"] || text["https"]) || !text["ipv4"] || !(text["boot"] || text["support"]) {
		return false
	}
	for word := range text {
		if httpBootExcluded[word] {
			return false
		}
	}
	for word := range words(attribute.DisplayName) {
		if httpBootInverted[word] {
			return false
		}
	}
	return true
}

// valueMeaning is "enabled", "disabled" or "" for an enumeration value: its
// display name, or its name with the attribute's name taken off the front,
// as some registries spell it.
func valueMeaning(attribute string, value BiosValue) string {
	for _, text := range []string{value.DisplayName, strings.TrimPrefix(strings.ToLower(value.Name), strings.ToLower(attribute))} {
		switch strings.ToLower(strings.TrimSpace(text)) {
		case "enabled", "enable", "on":
			return "enabled"
		case "disabled", "disable", "off":
			return "disabled"
		}
	}
	return ""
}

// FindHTTPBootSetting finds, by what the registry says and never by a
// vendor's attribute name, the attribute that turns UEFI HTTP boot over IPv4
// on. Exactly one attribute may describe itself so. It must be writable and
// shown, by its own flags and by every registry dependency that maps another
// attribute's current value onto them, and be an enumeration of exactly an
// enabled and a disabled value, or a boolean.
func FindHTTPBootSetting(registry BiosRegistry, current map[string]json.RawMessage) (HTTPBootSetting, error) {
	var found []BiosAttribute
	for _, attribute := range registry.Attributes {
		if describesHTTPBoot(attribute) {
			found = append(found, attribute)
		}
	}
	switch len(found) {
	case 0:
		return HTTPBootSetting{}, ErrNoHTTPBootSetting
	case 1:
	default:
		var names []string
		for _, attribute := range found {
			names = append(names, attribute.Name)
		}
		return HTTPBootSetting{}, fmt.Errorf("%w: %s", ErrHTTPBootSettingAmbiguous, strings.Join(names, ", "))
	}
	attribute := found[0]
	setting := HTTPBootSetting{Attribute: attribute.Name, DisplayName: attribute.DisplayName}
	if attribute.ReadOnly || attribute.Hidden || attribute.GrayOut || attribute.Immutable {
		return setting, ErrHTTPBootSettingLocked
	}
	var enabled, disabled []BiosValue
	switch attribute.Type {
	case "Boolean":
		setting.Enabled = json.RawMessage(`true`)
	case "Enumeration":
		for _, value := range attribute.Values {
			switch valueMeaning(attribute.Name, value) {
			case "enabled":
				enabled = append(enabled, value)
			case "disabled":
				disabled = append(disabled, value)
			}
		}
		if len(attribute.Values) != 2 || len(enabled) != 1 || len(disabled) != 1 || enabled[0].Name == "" {
			return setting, ErrHTTPBootSettingValues
		}
		setting.Enabled, _ = json.Marshal(enabled[0].Name)
	default:
		return setting, ErrHTTPBootSettingValues
	}
	value, ok := current[attribute.Name]
	if !ok {
		return setting, ErrHTTPBootSettingUnread
	}
	setting.Current = value
	if attribute.Type == "Enumeration" && !namesValue(value, enabled[0]) && !namesValue(value, disabled[0]) {
		switch {
		case strings.TrimSpace(string(value)) == "null":
			return setting, ErrHTTPBootSettingUnread
		case resemblesValue(value, attribute.Values):
			return setting, ErrHTTPBootSettingValues
		}
		if locked, known := dependencyLocks(registry, attribute.Name, current); locked || !known {
			return setting, ErrHTTPBootSettingLocked
		}
		return setting, ErrHTTPBootSettingOutOfRange
	}
	if attribute.Type == "Enumeration" && reportsDisplayNames(value, enabled[0], disabled[0]) {
		setting.Enabled, _ = json.Marshal(enabled[0].DisplayName)
	}
	if locked, known := dependencyLocks(registry, attribute.Name, current); locked || !known {
		return setting, ErrHTTPBootSettingLocked
	}
	return setting, nil
}

func reportsDisplayNames(current json.RawMessage, values ...BiosValue) bool {
	for _, value := range values {
		if value.DisplayName == "" || value.DisplayName == value.Name {
			return false
		}
	}
	for _, value := range values {
		if text, _ := json.Marshal(value.Name); SameValue(current, text) {
			return false
		}
	}
	for _, value := range values {
		if text, _ := json.Marshal(value.DisplayName); SameValue(current, text) {
			return true
		}
	}
	return false
}

// dependencyLocks evaluates the registry's Map dependencies that make the
// attribute read-only, hidden or greyed out from other attributes' current
// values. known is false for a dependency it cannot evaluate, which the
// caller treats as locking.
func dependencyLocks(registry BiosRegistry, name string, current map[string]json.RawMessage) (locked, known bool) {
	for _, dependency := range registry.Dependencies {
		rule := dependency.Dependency
		if rule.ToAttribute != name {
			continue
		}
		switch rule.ToProperty {
		case "ReadOnly", "Hidden", "GrayOut", "Immutable":
		default:
			continue
		}
		var to any
		if json.Unmarshal(rule.ToValue, &to) != nil {
			return false, false
		}
		if to != true && to != "true" {
			continue
		}
		if dependency.Type != "" && dependency.Type != "Map" {
			return false, false
		}
		result := false
		for i, term := range rule.MapFrom {
			if term.Property != "" && term.Property != "CurrentValue" {
				return false, false
			}
			value, ok := current[term.Attribute]
			if !ok {
				return false, false
			}
			equal := SameValue(value, term.Value) || sameEnumerationValue(registry, term.Attribute, value, term.Value)
			var holds bool
			switch term.Condition {
			case "EQU":
				holds = equal
			case "NEQ":
				holds = !equal
			default:
				return false, false
			}
			switch {
			case i == 0:
				result = holds
			case term.Terms == "AND":
				result = result && holds
			case term.Terms == "OR":
				result = result || holds
			default:
				return false, false
			}
		}
		if result {
			return true, true
		}
	}
	return false, true
}

func namesValue(current json.RawMessage, value BiosValue) bool {
	for _, form := range []string{value.Name, value.DisplayName} {
		if form == "" {
			continue
		}
		if text, _ := json.Marshal(form); SameValue(current, text) {
			return true
		}
	}
	return false
}

func (a BiosAttribute) Allows(value json.RawMessage) bool {
	switch a.Type {
	case "Boolean":
		return SameValue(value, json.RawMessage(`true`)) || SameValue(value, json.RawMessage(`false`))
	case "Enumeration":
		return slices.ContainsFunc(a.Values, func(allowed BiosValue) bool { return namesValue(value, allowed) })
	}
	return false
}

func resemblesValue(current json.RawMessage, values []BiosValue) bool {
	var text string
	if json.Unmarshal(current, &text) != nil {
		var number json.Number
		if json.Unmarshal(current, &number) != nil {
			return false
		}
		text = number.String()
	}
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(text), value.Name) || strings.EqualFold(strings.TrimSpace(text), value.DisplayName) {
			return true
		}
	}
	return false
}

func sameEnumerationValue(registry BiosRegistry, name string, a, b json.RawMessage) bool {
	for _, attribute := range registry.Attributes {
		if attribute.Name != name || attribute.Type != "Enumeration" {
			continue
		}
		for _, value := range attribute.Values {
			if namesValue(a, value) && namesValue(b, value) {
				return true
			}
		}
	}
	return false
}
