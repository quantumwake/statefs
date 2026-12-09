// pick: an interactive chooser for the places a name is otherwise typed
// — a context, a tenant seat. A select menu on a terminal (huh, the
// Bubble Tea form kit — the step toward a fuller TUI later), a numbered
// prompt when stdin is not one.
package verbs

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/charmbracelet/huh"
	"golang.org/x/term"
)

// pickOne asks the user to choose one of options (label → value). An
// empty options list is an error; a single option is chosen without
// asking.
func pickOne(title string, labels, values []string) (string, error) {
	if len(values) == 0 {
		return "", fmt.Errorf("%s: nothing to choose from", title)
	}

	if len(values) == 1 {
		return values[0], nil
	}

	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return pickNumbered(title, labels, values)
	}

	opts := make([]huh.Option[string], 0, len(values))
	for i := range values {
		opts = append(opts, huh.NewOption(labels[i], values[i]))
	}

	var chosen string
	sel := huh.NewSelect[string]().Title(title).Options(opts...).Value(&chosen)
	if err := huh.NewForm(huh.NewGroup(sel)).Run(); err != nil {
		return "", err
	}

	return chosen, nil
}

// stdin is shared by every prompt: a second bufio.Reader would lose the
// lines the first one buffered.
var stdin = bufio.NewReader(os.Stdin)

// pickNumbered is the non-terminal fallback: print, read a number.
func pickNumbered(title string, labels, values []string) (string, error) {
	fmt.Fprintln(os.Stderr, title)
	for i, l := range labels {
		fmt.Fprintf(os.Stderr, "  %d) %s\n", i+1, l)
	}

	fmt.Fprint(os.Stderr, "choose: ")
	line, err := stdin.ReadString('\n')
	if err != nil && line == "" {
		return "", fmt.Errorf("no choice")
	}

	n, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || n < 1 || n > len(values) {
		return "", fmt.Errorf("choose 1–%d", len(values))
	}

	return values[n-1], nil
}
