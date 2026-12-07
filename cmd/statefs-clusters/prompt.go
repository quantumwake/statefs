package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

// prompter asks the questions on a terminal, or reads the answers from
// a script on standard input, one line each.
type prompter struct {
	in  *bufio.Reader
	out io.Writer
	// readHidden reads one line with the terminal's echo off. nil when
	// standard input is not a terminal: the line is read as it is, and
	// nothing prints it.
	readHidden func() (string, error)
	// echo writes each answer after its prompt: standard input is a
	// script, so the terminal did not show it. Never for a secret.
	echo bool
}

func newPrompter(stdin io.Reader, out io.Writer) *prompter {
	p := &prompter{in: bufio.NewReader(stdin), out: out, echo: true}
	if f, ok := stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		fd := int(f.Fd())
		p.readHidden = func() (string, error) {
			b, err := term.ReadPassword(fd)
			fmt.Fprintln(out)
			return string(b), err
		}
		p.echo = false
	}
	return p
}

var errNoInput = errors.New("standard input ended before every question had an answer (use --non-interactive to fail on missing values instead)")

func (p *prompter) readLine() (string, error) {
	s, err := p.in.ReadString('\n')
	if err != nil && (s == "" || !errors.Is(err, io.EOF)) {
		if errors.Is(err, io.EOF) {
			return "", errNoInput
		}
		return "", err
	}
	return strings.TrimRight(s, "\r\n"), nil
}

func (p *prompter) section(title string) {
	fmt.Fprintf(p.out, "\n== %s\n", title)
}

// ask prompts for one answer until it is valid. An empty line takes the
// default; "-" is null for a question that may be null.
func (p *prompter) ask(q *question, c *ctx) (any, error) {
	def := q.defaultValue(c)
	if q.Required && q.DefaultFn == nil {
		def = nil
	}
	if q.Help != "" {
		fmt.Fprintf(p.out, "  %s\n", q.Help)
	}
	for {
		fmt.Fprint(p.out, promptLine(q, def))
		line, err := p.readLine()
		if err != nil {
			return nil, err
		}
		line = strings.TrimSpace(line)
		if p.echo {
			fmt.Fprintln(p.out, line)
		}
		var raw any = line
		switch {
		case line == "-" && q.Nullable:
			raw = nil
		case line == "":
			raw = def // nil for a required question: "an answer is necessary"
		}
		v, err := accept(q, raw, c)
		if err != nil {
			fmt.Fprintf(p.out, "  ! %v\n", err)
			continue
		}
		return v, nil
	}
}

func promptLine(q *question, def any) string {
	var b strings.Builder
	b.WriteString(q.Prompt)
	if q.Enum != nil {
		fmt.Fprintf(&b, " (%s)", strings.Join(q.Enum, ", "))
	}
	switch {
	case q.Kind == kBool:
		if d, _ := def.(bool); d {
			b.WriteString(" [Y/n]")
		} else {
			b.WriteString(" [y/N]")
		}
	case def != nil && display(def) != "":
		fmt.Fprintf(&b, " [%s]", display(def))
	case q.Nullable:
		b.WriteString(" [none]")
	}
	b.WriteString(": ")
	return b.String()
}

// secret prompts for a secret. On a terminal the echo is off. The value
// is never written to the output.
func (p *prompter) secret(s secretSpec) (string, error) {
	fmt.Fprintf(p.out, "%s (%s), input hidden: ", s.Env, s.What)
	if p.readHidden != nil {
		return p.readHidden()
	}
	v, err := p.readLine()
	fmt.Fprintln(p.out) // the end of the prompt line; never the value
	return strings.TrimSpace(v), err
}
