package store

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
)

// DefaultResourceVersionCap bounds resource_versions per resource when
// nothing says otherwise.
//
// A count rather than an age, for the same reason every other cap here is:
// what matters is how far behind a job may fall, not how old a version is. A
// resource nobody has polled in a month has not accumulated anything, while a
// busy one accumulates a row per version forever.
//
// The bound is not free of meaning. A version pruned here takes its
// job_versions row with it (ON DELETE CASCADE), so a `passed:` gate can no
// longer clear for it — correct, since a version out of history cannot be
// built, but it means a cap set below what a slow downstream job needs will
// hold that job back. Override with defaults.version_history: in the
// pipeline, or --version-history on the command line.
const DefaultResourceVersionCap = 1000

// VersionCap reads a version_history-shaped limit: zero is unbounded (docs/attempts-timeout.md's convention, where falling back to the default once made `version_history: 0` mean "cap at 1000"), and a negative one, which the schema keeps out of config, is unset rather than an error a storage call should invent.
func VersionCap(limit int) (n int, bounded bool) {
	if limit < 0 {
		return DefaultResourceVersionCap, true
	}

	return limit, limit > 0
}

// VersionKey is a version as the canonical JSON every version table keys on.
//
// A type rather than a string because two spellings of one version are two
// keys: a version marshalled some other way reaches a table as a version
// nobody recorded, and a passed: gate waits on it forever. EncodeVersion is
// the only constructor outside a driver; a driver hands back what it stored.
type VersionKey string

// EncodeVersion renders a version as its VersionKey. json.Marshal sorts map
// keys, so the same version always produces the same key.
func EncodeVersion(version map[string]any) (VersionKey, error) {
	encoded, err := json.Marshal(version)
	if err != nil {
		return "", fmt.Errorf("could not encode version: %w", err)
	}

	return VersionKey(encoded), nil
}

// EncodeVersions encodes a whole report once, for both the upsert and the floor query, which each used to encode every version again.
func EncodeVersions(versions []map[string]any) ([]VersionKey, error) {
	encoded := make([]VersionKey, 0, len(versions))

	for _, version := range versions {
		one, err := EncodeVersion(version)
		if err != nil {
			return nil, err
		}

		encoded = append(encoded, one)
	}

	return encoded, nil
}

// DecodeVersion parses one stored version, keeping numbers as exact digits.
func DecodeVersion(encoded VersionKey) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader([]byte(encoded)))
	decoder.UseNumber()

	var version map[string]any

	err := decoder.Decode(&version)
	if err != nil {
		return nil, fmt.Errorf("could not decode version: %w", err)
	}

	return version, nil
}

// DecodeVersions decodes a stored check history in order — what
// ResourceVersionsJSON hands back, for the caller that inspects fields.
func DecodeVersions(encoded []VersionKey) ([]map[string]any, error) {
	versions := make([]map[string]any, 0, len(encoded))

	for _, one := range encoded {
		version, err := DecodeVersion(one)
		if err != nil {
			return nil, err
		}

		versions = append(versions, version)
	}

	return versions, nil
}

// PinnedVersions is which of versions some pin names, each pin a queued trigger's stored JSON object of fields, matched as the get that claims it will match (resource.MatchesPin): every field present and equal as text. ponytail: a partial pin keeps every version it matches, not just the newest a get would select, so a broad pin holds the cap open while queued; narrow to the newest match per pin if that ever shows.
func PinnedVersions(versions []VersionKey, pins []string) ([]VersionKey, error) {
	fields := make([]map[string]string, 0, len(pins))

	for _, pin := range pins {
		var one map[string]string

		err := json.Unmarshal([]byte(pin), &one)
		if err != nil {
			return nil, fmt.Errorf("could not read a queued pin %q: %w", pin, err)
		}

		fields = append(fields, one)
	}

	var pinned []VersionKey

	for _, encoded := range versions {
		version, err := DecodeVersion(encoded)
		if err != nil {
			return nil, err
		}

		if slices.ContainsFunc(fields, func(pin map[string]string) bool { return matchesFields(version, pin) }) {
			pinned = append(pinned, encoded)
		}
	}

	return pinned, nil
}

// HeldPin is a pin no queue row records — a get's version: in the pipeline, or a process's --pin — that every prune spares while the handle holds it (Versions.HoldPins). An empty Resource applies it to every resource whose versions carry its fields, as a --pin does.
type HeldPin struct {
	Resource string
	Fields   map[string]string
}

// HeldVersions is, for each pin held for resource, the newest of versions (oldest first) it names: the one the get it pins selects (resource.SelectVersion), so a standing partial pin such as --pin branch=main keeps one version rather than holding the cap open for good.
func HeldVersions(versions []VersionKey, pins []HeldPin, resource string) ([]VersionKey, error) {
	var (
		decoded []map[string]any
		held    []VersionKey
	)

	for _, pin := range pins {
		if pin.Resource != "" && pin.Resource != resource {
			continue
		}

		if decoded == nil {
			var err error

			decoded, err = DecodeVersions(versions)
			if err != nil {
				return nil, err
			}
		}

		for i := len(decoded) - 1; i >= 0; i-- {
			//nolint:nilaway // decoded is DecodeVersions(versions), one entry per version, and i is under its len
			if matchesFields(decoded[i], pin.Fields) {
				held = append(held, versions[i]) //nolint:nilaway // decoded has one entry per version, so i is under len(versions)

				break
			}
		}
	}

	return held, nil
}

func matchesFields(version map[string]any, pin map[string]string) bool {
	for key, want := range pin {
		got, ok := version[key]
		if !ok || fmt.Sprint(got) != want {
			return false
		}
	}

	return true
}
