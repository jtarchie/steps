package tree

// Keeping a model's file paths inside the step's working directory when that directory is in a container.

import (
	"context"
	"fmt"
	"os"
	"path"
	"strings"

	"github.com/jtarchie/steps/internal/config"
)

// Resolve confines rel to the container's tree. The lexical half is the same predicate the host asks; the symlink half has to be asked of the container, because a link resolves against ITS root — where /etc/passwd is the image's, not this machine's.
func (c Container) Resolve(ctx context.Context, rel string) (string, error) {
	resolved, err := lexicalResolve(c.dir, rel)
	if err != nil {
		return "", err
	}

	answer, err := c.askLinks(ctx, rel, "pick "+shQuote(resolved))
	if err != nil {
		return "", err
	}

	return resolved, answer.rejectEscape(c.dir, rel)
}

// ResolveWrite closes the gap resolve leaves for a file that does not exist yet: a missing leaf has no link to follow, so a parent directory planted as a symlink out of the tree would never be looked at. The closest ancestor that does exist is checked instead, and only then are the parents created. Every question is one script, since each is a docker exec and they used to cost a call several of them (steps#407).
func (c Container) ResolveWrite(ctx context.Context, rel string) (string, error) {
	resolved, err := lexicalResolve(c.dir, rel)
	if err != nil {
		return "", err
	}

	q := shQuote(resolved)
	// `[ -e ]` follows links, so a dangling one reads as missing — and the write would create its target wherever it points.
	script := []string{"[ -e " + q + " ] && pick " + q, "[ -L " + q + " ] && { printf dangling; exit 0; }"}

	for ancestor := path.Dir(resolved); ancestor != c.dir && len(ancestor) > len(c.dir); ancestor = path.Dir(ancestor) {
		a := shQuote(ancestor)
		script = append(script, "[ -e "+a+" ] && pick "+a)
	}

	script = append(script, "pick "+shQuote(c.dir))

	answer, err := c.askLinks(ctx, rel, strings.Join(script, "\n"))
	if err != nil {
		return "", err
	}

	if answer.dangling {
		return "", fmt.Errorf("write_file: %q is a symlink to a path that does not exist, and writing through it could create a file outside the working directory", rel)
	}

	return resolved, answer.rejectEscape(c.dir, rel)
}

// lexicalResolve is ResolvePath's string half for a container's tree. config.ConfinedPath is POSIX already, which a container's paths always are whatever this process is running on.
func lexicalResolve(dir, rel string) (string, error) {
	resolved, inside := config.ConfinedPath(dir, rel)
	if !inside {
		return "", fmt.Errorf("path %q escapes the working directory", rel)
	}

	return resolved, nil
}

// linkAnswer is where one path and the tree's root really lead, as readlink -f (present in both busybox and GNU coreutils) told the container.
type linkAnswer struct {
	dangling         bool
	target, base     string
	targetOK, baseOK bool
}

// askLinks runs body with pick defined: pick P answers P's and the root's readlink -f with their exit statuses and ends the script. The root's line comes before the target's so a newline in a model-chosen name can only lengthen the last field.
func (c Container) askLinks(ctx context.Context, rel, body string) (linkAnswer, error) {
	script := "pick() { t=$(readlink -f -- \"$1\"); ts=$?; b=$(readlink -f -- " + shQuote(c.dir) + "); bs=$?; printf 'pick\n%s\n%s\n%s\n%s' \"$ts\" \"$bs\" \"$b\" \"$t\"; exit 0; }\n" + body

	out, code, err := c.read(ctx, script)
	if err != nil {
		return linkAnswer{}, err
	}

	if code == 0 && out == "dangling" {
		return linkAnswer{dangling: true}, nil
	}

	fields := strings.SplitN(out, "\n", 5)
	if code != 0 || len(fields) != 5 || fields[0] != "pick" {
		return linkAnswer{}, fmt.Errorf("%w: resolving %q answered %q", ErrNoAccess, rel, out)
	}

	target, base := strings.TrimSpace(fields[4]), strings.TrimSpace(fields[3])

	return linkAnswer{
		target:   target,
		targetOK: fields[1] == "0" && target != "",
		base:     base,
		baseOK:   fields[2] == "0" && base != "",
	}, nil
}

// rejectEscape is the verdict on where a path really leads. A path with no target is not an escape — the tool that opens it will say it is missing, and there is nothing to leak from a name pointing at nothing — which is the same answer the host gives for an unresolvable link.
func (a linkAnswer) rejectEscape(dir, rel string) error {
	if !a.targetOK {
		return nil
	}

	if !a.baseOK {
		return fmt.Errorf("readlink %s: %w", dir, os.ErrNotExist)
	}

	_, inside := config.ConfinedPath(a.base, a.target)
	if !inside {
		return fmt.Errorf("path %q escapes the working directory (resolves to %q via a symlink)", rel, a.target)
	}

	return nil
}
