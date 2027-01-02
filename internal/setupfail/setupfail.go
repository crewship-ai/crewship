// Package setupfail is what Crewship says about a crew environment or service
// that could not be set up. A setup command and its output can hold a secret of
// the person who wrote it, so an error names the step, the command's number, the
// exit code and the kind of failure, and never the text itself. No role is
// shown more: managing a crew is not a right to read the values it uses.
package setupfail

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
)

// Kind is why a step failed, as far as its output or its error tells. Code that
// decides on a failure reads the kind, not the text.
type Kind string

const (
	Unknown  Kind = ""
	Disk     Kind = "disk"
	Network  Kind = "network"
	Timeout  Kind = "timeout"
	Stopped  Kind = "stopped"
	Denied   Kind = "denied"
	NotFound Kind = "not_found"
	Version  Kind = "version"
	NoOutput Kind = "no_output"
	Internal Kind = "internal"

	Checksum   Kind = "checksum"
	Unverified Kind = "unverified"
	Memory     Kind = "memory"
	NoCLI      Kind = "no_cli"
	Platform   Kind = "platform"
	UnsafePath Kind = "unsafe_path"
	CLICheck   Kind = "cli_check"
	CLIPin     Kind = "cli_pin"
	Config     Kind = "config"
	Privileged Kind = "privileged"
	LoaderEnv  Kind = "loader_env"
	Feature    Kind = "feature"
	Builder    Kind = "builder"
	NoImage    Kind = "no_image"
	Engine     Kind = "engine"
	Unread     Kind = "unread"
	Limited    Kind = "limited"
)

var kindText = map[Kind]string{
	Unknown:  "the cause is not shown because it may contain private data",
	Disk:     "the server does not have enough free disk space",
	Network:  "a download or a network connection failed",
	Timeout:  "it did not finish in time",
	Stopped:  "it was stopped before it finished",
	Denied:   "access was denied",
	NotFound: "something it needs was not found",
	Version:  "the installed CLI version is not the expected one; check the installer and PATH, then rebuild the environment without cache",
	NoOutput: "the build tool ended without any output, which usually means it did not reach the container runtime",
	Internal: "an internal error",

	Checksum:   "a downloaded file does not match its expected checksum, so it was not used; it may be incomplete or altered",
	Unverified: "a downloaded release could not be verified and installed, so it was not used",
	Memory:     "the command was killed, most often because it ran out of memory; see container.build.scratch_memory_mb",
	NoCLI:      "the CLI an agent of this crew uses is not installed in the environment; check the installer and PATH",
	Platform:   "this processor or operating system is not supported; Linux on amd64 or arm64 is needed",
	UnsafePath: "the base image has an unsafe installation folder: a link, or a folder someone other than root can write to",
	CLICheck:   "the required AI CLI startup check did not pass, so the new environment was not used",
	CLIPin:     "an installed AI CLI does not have the exact version this crew asks for, so the new environment was not used",
	Config:     "the environment configuration is not valid or asks for something that is not allowed; check the image, features, tools, mounts and variables of the crew",
	Privileged: "the crew asks for privileged mode, which this server or workspace does not allow; turn it off for the crew or ask an instance administrator",
	LoaderEnv:  "the environment sets a loader variable that stops privileged commands; remove LD_* and similar variables from the crew or its image",
	Feature:    "a feature of the environment is not usable: it is incomplete, too large, or conflicts with another one",
	Builder:    "this server has no working way to build images; an administrator has to check the container runtime",
	NoImage:    "the build ended without a usable image; rebuild the environment without cache",
	Unread:     "the version of the installed AI CLI could not be checked; send your message again",
	Limited:    "a registry limits downloads from this server right now; try again later",
	Engine:     "the container engine did not answer; an administrator has to check that it runs and is not overloaded",
}

// Error is a failed setup step. Error() is safe to store, log and show. Unwrap
// keeps the cause for errors.Is and errors.As only: do not print it.
type Error struct {
	Step      string // where, for example postCreateCommand
	Subject   string // the devcontainer feature, when the step belongs to one
	Number    int    // which command of the step, from 1
	Of        int
	ExitCode  int // 0 when no command ended with an error
	Kind      Kind
	Transient bool // a download broke off; a retry can help
	cause     error
}

const subjectPattern = `[A-Za-z0-9][A-Za-z0-9._-]{0,99}`

var (
	name      = regexp.MustCompile(`^` + subjectPattern + `$`)
	canonical = regexp.MustCompile(`^environment setup failed(?: at step ` + subjectPattern + `)?(?: \(feature ` + subjectPattern + `\))?(?:, command \d+ of \d+)?(?:, exit code -?\d+)?: (.+)$`)

	// transient matches download failures a retry can fix: a connection reset,
	// a broken HTTP/2 stream, a DNS or TLS hiccup, a timeout. It never matches a
	// failure the build itself caused.
	transient = regexp.MustCompile(`curl: \((6|7|18|28|35|52|56|92)\)|Temporary failure resolving|Could not resolve host|Connection reset by peer|TLS handshake timeout|i/o timeout|unexpected EOF|Hash Sum mismatch`)
)

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString("environment setup failed")
	if name.MatchString(e.Step) {
		b.WriteString(" at step " + e.Step)
	}
	if name.MatchString(e.Subject) {
		b.WriteString(" (feature " + e.Subject + ")")
	}
	if e.Number > 0 && e.Of > 0 {
		fmt.Fprintf(&b, ", command %d of %d", e.Number, e.Of)
	}
	if e.ExitCode != 0 {
		fmt.Fprintf(&b, ", exit code %d", e.ExitCode)
	}
	return b.String() + ": " + KindText(e.Kind)
}

// KindText is the kind as a person reads it.
func KindText(k Kind) string {
	if text, ok := kindText[k]; ok {
		return text
	}
	return kindText[Unknown]
}

func (e *Error) Unwrap() error { return e.cause }

// At places the failure at one command of a step.
func (e *Error) At(number, of int) *Error { e.Number, e.Of = number, of; return e }

// Exit is a step whose command ended with a code other than 0. The output only
// decides the kind. cause may be nil.
func Exit(step, feature string, code int, output string, cause error) *Error {
	return &Error{Step: step, Subject: feature, ExitCode: code, Kind: kindOf(output), Transient: transient.MatchString(output), cause: cause}
}

// Wrap is a step that failed with err: its command could not be run at all.
func Wrap(step, feature string, err error) *Error {
	e := From(err)
	if e.Step == "" {
		e.Step = step
	}
	if e.Subject == "" {
		e.Subject = feature
	}
	return e
}

// Build is an image build that failed. output is what the build tool printed.
func Build(step, output string, err error) *Error {
	e := Exit(step, "", 0, output, err)
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		e.ExitCode = exit.ExitCode()
	}
	if e.Kind == Unknown {
		e.Kind = kindOf(err.Error())
	}
	if strings.TrimSpace(output) == "" && (e.Kind == Unknown || e.Kind == Stopped) && !errors.Is(err, context.Canceled) {
		e.Kind = NoOutput
	}
	return e
}

type atStep struct {
	step string
	err  error
}

func (s *atStep) Error() string { return s.err.Error() }
func (s *atStep) Unwrap() error { return s.err }

// AtStep remembers the step for From and changes nothing else about err.
func AtStep(step string, err error) error { return &atStep{step, err} }

// From is err as it may leave the setup. It keeps what a failed step said about
// itself and reduces any other error to its kind.
func From(err error) *Error {
	if err == nil {
		return nil
	}
	out := &Error{}
	var inner *Error
	if errors.As(err, &inner) {
		*out = *inner
	} else {
		out.Kind, out.Transient = kindOf(err.Error()), transient.MatchString(err.Error())
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			out.Kind = Timeout
		case errors.Is(err, context.Canceled):
			out.Kind = Stopped
		}
	}
	var at *atStep
	if out.Step == "" && errors.As(err, &at) {
		out.Step = at.step
	}
	out.cause = err
	return out
}

// IsTransient reports a download that broke off.
func IsTransient(err error) bool {
	var e *Error
	return err != nil && (errors.As(err, &e) && e.Transient || transient.MatchString(err.Error()))
}

// Text is a stored failure as a reader gets it. Rows of earlier versions quote
// the command and its output; only the kind of those is kept.
func Text(stored string) string {
	if stored == "" {
		return ""
	}
	for _, s := range fixed {
		if stored == s {
			return stored
		}
	}
	if m := canonical.FindStringSubmatch(stored); m != nil {
		for _, text := range kindText {
			if m[1] == text {
				return stored
			}
		}
	}
	return (&Error{Kind: kindOf(stored)}).Error()
}

// Sentences Crewship writes itself about a build that never ran a command.
const (
	NoBuildSlot  = "No build slot became available in time. Try again."
	KeptChanging = "environment definition kept changing during build; retry after editing has settled"
)

var fixed = []string{NoBuildSlot, KeptChanging}

// IsFixed reports an error that is one of those sentences.
func IsFixed(err error) bool {
	return err != nil && (err.Error() == NoBuildSlot || err.Error() == KeptChanging)
}

// StoredKind is the kind a stored failure names, also when only its text is left.
func StoredKind(stored string) Kind {
	if m := canonical.FindStringSubmatch(stored); m != nil {
		for kind, text := range kindText {
			if m[1] == text {
				return kind
			}
		}
	}
	return kindOf(stored)
}

func kindOf(text string) Kind {
	lower := strings.ToLower(text)
	has := func(parts ...string) bool {
		for _, p := range parts {
			if strings.Contains(lower, p) {
				return true
			}
		}
		return false
	}
	switch {
	case has("no space left on device", "not enough free disk space"):
		return Disk
	case has("checksum mismatch", "error verifying sha256 checksum", "manifest digest does not match its pin", "did not match its requested digest"):
		return Checksum
	case has("could not verify and install the release archive"):
		return Unverified
	case has("installed cli version could not be read"):
		return Unread
	case has("cli version check failed", "holds no valid version record", "installed version did not match the pinned release", "opencode 2 is required"):
		return Version
	case has("ai cli startup check required: ") && has("does not match requested version"):
		return CLIPin
	case has("ai cli startup check required: "):
		return CLICheck
	case has("adapter cli not installed in this image"):
		return NoCLI
	case has("requires linux on amd64 or arm64"):
		return Platform
	case has("is not a trusted image path"):
		return UnsafePath
	case has("build command returned exit 137"):
		return Memory
	case has("toomanyrequests", "too many requests", "pull rate limit"):
		return Limited
	case has("could not download pinned"):
		return Network
	case transient.MatchString(text), has("connection refused", "no such host", "network is unreachable", "network unreachable"):
		return Network
	case has("deadline exceeded", "timed out"):
		return Timeout
	case has("context canceled"):
		return Stopped
	case has("permission denied", "pull access denied", "unauthorized", "forbidden"):
		return Denied
	case has("manifest unknown", "no such image", "command not found", "unable to locate package", "missing mise installations"):
		return NotFound
	case has("toolchain inventory did not verify"):
		return Version
	case has("stopped responding after"):
		return Timeout
	case has("privileged mode"):
		return Privileged
	case has("privileged exec refused", "presence-only loader variable"):
		return LoaderEnv
	case has("feature dependency", "outside its oci collection", "but the graph selects", "requires conflicting options", "missing install.sh",
		"missing devcontainer-feature.json", "has no layers", "unexpected trailing data in feature layer", "exceeds max size",
		"exceeds cumulative size cap", "no verified oci manifest digest", "no feature downloader is configured"):
		return Feature
	case has("no image builder available", "does not support explicit rebuilds", "no buildkit-capable", "refusing a docker cli image build",
		"`container` cli not available"):
		return Builder
	case has("never appeared in the image store", "immutable image identity", "immutable image id", "conflicting image id", "immutable identity",
		"differs from inspected config id"):
		return NoImage
	case has("the container engine did not answer"):
		return Engine
	case has("devcontainer: image is required", "devcontainer: base image is required", "devcontainer: invalid", "devcontainer: unsupported",
		"devcontainer: capability not allowed", "devcontainer: mount ", "devcontainer: common-utils must", "map[string]string",
		"no base image in devcontainer", "mise: invalid", "mise: too many", "mise: line ", "mise: env value", "mise: ai_cli_check must",
		"mise lock: ", "mise lock requires", "mise_config exceeds", "invalid feature id"):
		return Config
	}
	return Unknown
}
