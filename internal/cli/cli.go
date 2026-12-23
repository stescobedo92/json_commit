// Package cli is the command line of json_commit: the server and a client
// for it, in one program.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"strings"
)

// Version is the version of the program. Releases set it when they build.
var Version = "dev"

const envPrefix = "JSON_COMMIT_"

const usage = `json_commit is a commit log service and the command-line client for it.

Usage:
  json_commit [serve] [flags]     start the server
  json_commit <command> [flags]   talk to a running server

Server:
  serve      start the server (the default when no command is given)

Client:
  produce    append records: one per argument, or one per line of standard input
  read       print records
  tail       print records as they arrive
  info       describe a topic
  topics     list, create and delete topics
  consumers  list consumer groups, or commit and reset their offsets
  nack       copy the next record of a group to its dead-letter topic
  export     write the records of a topic to standard output, one JSON document per line
  import     append the records read from standard input
  snapshot   download a consistent copy of a topic
  health     check that the server is running

Other:
  version    print the version
  help       print this text

Run "json_commit <command> -h" to see the flags of a command. Flags go before
the other arguments.

Every flag can also be set with an environment variable named after it:
--data-dir is JSON_COMMIT_DATA_DIR. A flag wins over its variable.
`

// App runs the command line. Its fields are what a command reads and writes,
// so that it can be driven from a test.
type App struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// Getenv looks up an environment variable.
	Getenv func(string) string

	// onListen is called with the address the server listens on.
	onListen func(net.Addr)
}

// usageError is a mistake in how the program was called. It ends the program
// with exit code 2.
type usageError struct {
	err error
	// shown is set when the message is already on standard error.
	shown bool
}

func (e usageError) Error() string { return e.err.Error() }

func usagef(format string, args ...any) error {
	return usageError{err: fmt.Errorf(format, args...)}
}

// Run executes the command in args and returns the exit code: 0 when it
// worked, 1 when it failed and 2 when it was called in a wrong way. Commands
// that keep running, such as serve and tail, stop when ctx ends.
func (a *App) Run(ctx context.Context, args []string) int {
	command := "serve"
	if len(args) > 0 {
		switch first := args[0]; {
		case first == "help" || first == "-h" || first == "-help" || first == "--help":
			fmt.Fprint(a.Stdout, usage)
			return 0
		case !strings.HasPrefix(first, "-"):
			command, args = first, args[1:]
		}
	}

	commands := map[string]func(context.Context, []string) error{
		"serve":     a.serve,
		"produce":   a.produce,
		"read":      a.read,
		"tail":      a.tail,
		"info":      a.info,
		"topics":    a.topics,
		"consumers": a.consumers,
		"nack":      a.nack,
		"export":    a.export,
		"snapshot":  a.snapshot,
		"import":    a.importRecords,
		"health":    a.health,
		"version":   a.version,
	}
	run, ok := commands[command]
	if !ok {
		fmt.Fprintf(a.Stderr, "json_commit: unknown command %q\n\n%s", command, usage)
		return 2
	}

	err := run(ctx, args)
	var ue usageError
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return 0
	case errors.As(err, &ue):
		if !ue.shown {
			fmt.Fprintf(a.Stderr, "json_commit %s: %v\n", command, err)
		}
		return 2
	default:
		fmt.Fprintf(a.Stderr, "json_commit %s: %v\n", command, err)
		return 1
	}
}

func (a *App) version(context.Context, []string) error {
	_, err := fmt.Fprintf(a.Stdout, "json_commit %s\n", Version)
	return err
}

// flagSet starts the flags of a command. synopsis is how the command is
// called, for its help.
func (a *App) flagSet(name, synopsis string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(a.Stderr)
	fs.Usage = func() {
		fmt.Fprintf(a.Stderr, "Usage: json_commit %s\n\nFlags:\n", synopsis)
		fs.PrintDefaults()
	}
	return fs
}

// parse reads the flags from args, and then from the environment those that
// args did not set.
func (a *App) parse(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return usageError{err: err, shown: true} // the flag package printed it
	}
	given := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })

	var err error
	fs.VisitAll(func(f *flag.Flag) {
		if err != nil || given[f.Name] {
			return
		}
		name := envPrefix + strings.ToUpper(strings.ReplaceAll(f.Name, "-", "_"))
		if value := a.Getenv(name); value != "" {
			if serr := fs.Set(f.Name, value); serr != nil {
				err = usagef("invalid value %q in %s: %v", value, name, serr)
			}
		}
	})
	return err
}
