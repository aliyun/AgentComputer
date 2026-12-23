package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"

	"golang.org/x/term"
)

// outputFormat selects how a command renders its result.
type outputFormat string

const (
	// formatText is for a person reading a terminal: bare values, no envelope.
	formatText outputFormat = "text"
	// formatJSON is for a script: the server's own shape, indented.
	formatJSON outputFormat = "json"
)

func parseOutputFormat(s string) (outputFormat, error) {
	switch outputFormat(s) {
	case formatText:
		return formatText, nil
	case formatJSON:
		return formatJSON, nil
	default:
		return "", fmt.Errorf("unknown output format %q: use text or json", s)
	}
}

// printer writes everything a command has to say. Results go to stdout so they
// can be piped; notices and warnings go to stderr so they do not corrupt what is
// piped.
type printer struct {
	stdout  io.Writer
	stderr  io.Writer
	format  outputFormat
	quiet   bool
	verbose bool
	color   bool
}

func newPrinter(opts *globalOptions) *printer {
	return &printer{
		stdout:  os.Stdout,
		stderr:  os.Stderr,
		format:  opts.format,
		quiet:   opts.quiet,
		verbose: opts.verbose,
		color:   useColor(opts.noColor),
	}
}

// useColor honours --no-color and NO_COLOR, and stays off when stderr is not a
// terminal so escape codes never land in a log file.
func useColor(disabled bool) bool {
	if disabled || os.Getenv("NO_COLOR") != "" {
		return false
	}
	return term.IsTerminal(int(os.Stderr.Fd()))
}

func (p *printer) printf(format string, args ...any) {
	fmt.Fprintf(p.stdout, format, args...)
}

// writeRaw puts bytes on stdout untouched. It exists for a file's own contents,
// which must not pass through a format string: a percent sign in a fetched file
// is not a verb.
func (p *printer) writeRaw(b []byte) error {
	_, err := p.stdout.Write(b)
	return err
}

// stderrf relays a remote command's own stderr. It carries no tag and ignores
// --quiet, because it is the command's output rather than something agc has to
// say about it.
func (p *printer) stderrf(format string, args ...any) {
	fmt.Fprintf(p.stderr, format, args...)
}

// warnf reports something the user should know but that did not fail the
// command: an output that was truncated, a timeout the server clamped.
func (p *printer) warnf(format string, args ...any) {
	if p.quiet {
		return
	}
	p.tagged("warning", "\033[33m", format, args...)
}

// noticef reports a decision agc made on the user's behalf, such as staging a
// script as a file because it was too long to pass as an argument.
func (p *printer) noticef(format string, args ...any) {
	if p.quiet {
		return
	}
	p.tagged("agc", "\033[36m", format, args...)
}

// debugf is for --verbose only: which server was resolved, which path was taken.
func (p *printer) debugf(format string, args ...any) {
	if !p.verbose {
		return
	}
	p.tagged("debug", "\033[90m", format, args...)
}

func (p *printer) tagged(tag, colorCode, format string, args ...any) {
	label := tag + ":"
	if p.color {
		label = colorCode + label + "\033[0m"
	}
	fmt.Fprintf(p.stderr, "%s %s\n", label, fmt.Sprintf(format, args...))
}

// json renders v as indented JSON on stdout. Commands call it when the format is
// formatJSON, so that `-o json` returns the server's shape rather than a
// reformatting of the text output.
func (p *printer) json(v any) error {
	enc := json.NewEncoder(p.stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
