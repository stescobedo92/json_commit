package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/stescobedo92/json_commit/client"
)

// Lines of standard input are sent in requests of up to produceBatch
// records and about produceBatchBytes of values. A request grows by a third
// when the values are encoded, and has to stay below the limit of the
// server, 16 MiB unless it was changed.
const (
	produceBatch      = 500
	produceBatchBytes = 4 << 20
)

// clientFlags are the flags every client command has.
type clientFlags struct {
	server string
	apiKey string
	topic  string
}

func addClientFlags(fs *flag.FlagSet) *clientFlags {
	f := &clientFlags{}
	fs.StringVar(&f.server, "server", "http://localhost:8080", "URL of the server")
	fs.StringVar(&f.apiKey, "api-key", "", "API key, when the server asks for one; prefer JSON_COMMIT_API_KEY, which other users of the machine cannot see")
	fs.StringVar(&f.topic, "topic", "", `topic to work on (default "default")`)
	return f
}

func (f *clientFlags) client() (*client.Client, error) {
	c, err := client.New(f.server, client.WithAPIKey(f.apiKey), client.WithTopic(f.topic))
	if err != nil {
		return nil, usageError{err: err}
	}
	return c, nil
}

// headerFlag collects the values of a flag that is repeated, each one as
// name=value.
type headerFlag map[string]string

func (h *headerFlag) Set(s string) error {
	name, value, ok := strings.Cut(s, "=")
	if !ok || name == "" {
		return errors.New("use name=value")
	}
	if *h == nil {
		*h = make(headerFlag)
	}
	(*h)[name] = value
	return nil
}

func (h *headerFlag) String() string { return "" }

// produceConditions reads the conditional-append flags. An empty string
// means the flag was not set.
func produceConditions(offset, keyOffset string, newKey bool) (client.Conditions, error) {
	var cond client.Conditions
	if offset != "" {
		n, err := strconv.ParseUint(offset, 10, 64)
		if err != nil {
			return cond, usagef("invalid --expected-offset %q", offset)
		}
		cond.Offset = &n
	}
	if keyOffset != "" && newKey {
		return cond, usagef("--expected-key-offset and --expect-new-key cannot be used together")
	}
	if keyOffset != "" {
		n, err := strconv.ParseUint(keyOffset, 10, 64)
		if err != nil {
			return cond, usagef("invalid --expected-key-offset %q", keyOffset)
		}
		cond.KeyOffset = &n
	}
	cond.NewKey = newKey
	return cond, nil
}

func printRecord(w io.Writer, r client.Record, asJSON bool) error {
	if !asJSON {
		_, err := fmt.Fprintf(w, "%s\n", r.Value)
		return err
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s\n", data)
	return err
}

func (a *App) produce(ctx context.Context, args []string) error {
	fs := a.flagSet("produce", "produce [flags] [value ...]\n\nAppends one record per value. Without values, appends one record per line of standard input.")
	cf := addClientFlags(fs)
	key := fs.String("key", "", "key of the records")
	var headers headerFlag
	fs.Var(&headers, "header", "header of the records, as name=value; repeat the flag for more than one")
	idempotencyKey := fs.String("idempotency-key", "", "makes the command safe to run again: the server stores the records once")
	expectedOffset := fs.String("expected-offset", "", "append only when the next offset of the topic is this one")
	expectedKeyOffset := fs.String("expected-key-offset", "", "append only when the latest record of --key has this offset")
	expectNewKey := fs.Bool("expect-new-key", false, "append only when --key has no record yet")
	if err := a.parse(fs, args); err != nil {
		return err
	}
	cond, err := produceConditions(*expectedOffset, *expectedKeyOffset, *expectNewKey)
	if err != nil {
		return err
	}
	c, err := cf.client()
	if err != nil {
		return err
	}

	requests := 0
	send := func(values [][]byte) error {
		if len(values) == 0 {
			return nil
		}
		var opts []client.ProduceOption
		if *idempotencyKey != "" {
			// Each request needs its own key. Numbering them keeps the keys
			// the same when the command runs again over the same input.
			k := *idempotencyKey
			if requests > 0 {
				k += "." + strconv.Itoa(requests)
			}
			opts = append(opts, client.IdempotencyKey(k))
		}
		requests++

		records := make([]client.Record, len(values))
		for i, v := range values {
			records[i] = client.Record{Key: *key, Headers: headers, Value: v}
		}
		first, last := uint64(0), uint64(0)
		if len(records) == 1 {
			first, err = c.ProduceIf(ctx, records[0], cond, opts...)
			last = first
		} else {
			first, last, err = c.ProduceBatchIf(ctx, records, cond, opts...)
		}
		if err != nil {
			return err
		}
		for offset := first; offset <= last; offset++ {
			fmt.Fprintln(a.Stdout, offset)
		}
		return nil
	}

	if fs.NArg() > 0 {
		values := make([][]byte, fs.NArg())
		for i, arg := range fs.Args() {
			values[i] = []byte(arg)
		}
		return send(values)
	}

	var (
		batch      [][]byte
		batchBytes int
	)
	sc := bufio.NewScanner(a.Stdin)
	sc.Buffer(make([]byte, 64<<10), 64<<20)
	for sc.Scan() {
		if len(sc.Bytes()) == 0 {
			continue
		}
		batch = append(batch, append([]byte(nil), sc.Bytes()...))
		batchBytes += len(sc.Bytes())
		if len(batch) == produceBatch || batchBytes >= produceBatchBytes {
			if err := send(batch); err != nil {
				return err
			}
			batch, batchBytes = batch[:0], 0
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("read standard input: %w", err)
	}
	return send(batch)
}

func (a *App) read(ctx context.Context, args []string) error {
	fs := a.flagSet("read", "read [flags] [offset]\n\nPrints the record at offset, or a range of records when no offset is given.")
	cf := addClientFlags(fs)
	from := fs.String("from", "", `where to start: an offset, "earliest" or "latest" (default "earliest")`)
	limit := fs.Int("limit", 100, "maximum number of records, up to 1000")
	key := fs.String("key", "", "print only records with this key")
	keyPrefix := fs.String("key-prefix", "", "print only records whose key starts with this")
	header := fs.String("header", "", "print only records with this header, as name=value")
	asJSON := fs.Bool("json", false, "print whole records as JSON instead of only their values")
	if err := a.parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return usagef("read takes one offset at most")
	}
	var single *uint64
	if fs.NArg() == 1 {
		offset, err := strconv.ParseUint(fs.Arg(0), 10, 64)
		if err != nil {
			return usagef("invalid offset %q", fs.Arg(0))
		}
		single = &offset
	}
	c, err := cf.client()
	if err != nil {
		return err
	}

	if single != nil {
		rec, err := c.Read(ctx, *single)
		if err != nil {
			return err
		}
		return printRecord(a.Stdout, rec, *asJSON)
	}
	records, _, err := c.ReadRange(ctx, client.ReadOptions{From: *from, Limit: *limit, Key: *key, KeyPrefix: *keyPrefix, Header: *header})
	if err != nil {
		return err
	}
	for _, rec := range records {
		if err := printRecord(a.Stdout, rec, *asJSON); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) tail(ctx context.Context, args []string) error {
	fs := a.flagSet("tail", "tail [flags]\n\nPrints records as they arrive, until interrupted.")
	cf := addClientFlags(fs)
	from := fs.String("from", "", `where to start: an offset, "earliest" or "latest" (default: where --group left off, or "latest")`)
	group := fs.String("group", "", "consumer group: its offset is committed as records are printed, and the next tail with the same group continues from there")
	member := fs.String("member", "", "hold the group exclusively under this name, and renew the lease until the command stops")
	leaseTTL := fs.Duration("lease-ttl", 30*time.Second, "how long the lease lasts without a renewal; the command renews it sooner")
	key := fs.String("key", "", "print only records with this key")
	keyPrefix := fs.String("key-prefix", "", "print only records whose key starts with this")
	header := fs.String("header", "", "print only records with this header, as name=value")
	asJSON := fs.Bool("json", false, "print whole records as JSON instead of only their values")
	if err := a.parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usagef("unexpected argument %q", fs.Arg(0))
	}
	if *member != "" && *group == "" {
		return usagef("--member needs --group")
	}
	c, err := cf.client()
	if err != nil {
		return err
	}

	err = c.Tail(ctx, client.TailOptions{From: *from, Group: *group, Member: *member, LeaseTTL: *leaseTTL, Key: *key, KeyPrefix: *keyPrefix, Header: *header}, func(rec client.Record) error {
		return printRecord(a.Stdout, rec, *asJSON)
	})
	if ctx.Err() != nil {
		return nil // interrupted, which is how a tail ends
	}
	return err
}

func (a *App) info(ctx context.Context, args []string) error {
	fs := a.flagSet("info", "info [flags]\n\nDescribes a topic: its offsets, how many records it holds and their size.")
	cf := addClientFlags(fs)
	if err := a.parse(fs, args); err != nil {
		return err
	}
	c, err := cf.client()
	if err != nil {
		return err
	}
	topic, err := c.Info(ctx)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(topic, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(a.Stdout, "%s\n", data)
	return err
}

func (a *App) topics(ctx context.Context, args []string) error {
	fs := a.flagSet("topics", "topics [flags] [create <name> | delete <name>]\n\nLists the topics, or creates or deletes one.")
	cf := addClientFlags(fs)
	if err := a.parse(fs, args); err != nil {
		return err
	}
	action, name := fs.Arg(0), fs.Arg(1)
	switch {
	case fs.NArg() == 0:
	case fs.NArg() == 2 && (action == "create" || action == "delete"):
	default:
		return usagef("use: topics, topics create <name> or topics delete <name>")
	}
	c, err := cf.client()
	if err != nil {
		return err
	}

	switch action {
	case "create":
		_, err = c.CreateTopic(ctx, name)
		return err
	case "delete":
		return c.DeleteTopic(ctx, name)
	}
	list, err := c.Topics(ctx)
	if err != nil {
		return err
	}
	for _, t := range list {
		fmt.Fprintln(a.Stdout, t.Name)
	}
	return nil
}

func (a *App) export(ctx context.Context, args []string) error {
	fs := a.flagSet("export", "export [flags] > file\n\nWrites the records of a topic to standard output, one JSON document per line.")
	cf := addClientFlags(fs)
	if err := a.parse(fs, args); err != nil {
		return err
	}
	c, err := cf.client()
	if err != nil {
		return err
	}
	return c.Export(ctx, a.Stdout)
}

func (a *App) importRecords(ctx context.Context, args []string) error {
	fs := a.flagSet("import", "import [flags] < file\n\nAppends the records read from standard input, in the format export writes.")
	cf := addClientFlags(fs)
	if err := a.parse(fs, args); err != nil {
		return err
	}
	c, err := cf.client()
	if err != nil {
		return err
	}
	imported, err := c.Import(ctx, a.Stdin)
	if err != nil {
		return fmt.Errorf("%w; %d records were imported before the problem", err, imported)
	}
	_, err = fmt.Fprintf(a.Stdout, "imported %d records\n", imported)
	return err
}

func (a *App) consumers(ctx context.Context, args []string) error {
	if len(args) > 0 && args[0] == "commit" {
		return a.commitGroup(ctx, args[1:])
	}
	if len(args) > 0 && args[0] == "reset" {
		return a.resetGroup(ctx, args[1:])
	}
	fs := a.flagSet("consumers", "consumers [flags]\n\nLists the consumer groups of a topic.\n\n  consumers commit --group NAME --offset N\n  consumers reset --group NAME")
	cf := addClientFlags(fs)
	if err := a.parse(fs, args); err != nil {
		return err
	}
	c, err := cf.client()
	if err != nil {
		return err
	}
	groups, err := c.Consumers(ctx)
	if err != nil {
		return err
	}
	for _, g := range groups {
		if _, err := fmt.Fprintf(a.Stdout, "%s %d lag %d\n", g.Name, g.Offset, g.Lag); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) commitGroup(ctx context.Context, args []string) error {
	fs := a.flagSet("consumers commit", "consumers commit [flags]")
	cf := addClientFlags(fs)
	group := fs.String("group", "", "consumer group")
	offset := fs.Uint64("offset", 0, "next offset the group will read")
	if err := a.parse(fs, args); err != nil {
		return err
	}
	if *group == "" {
		return usagef("--group is required")
	}
	c, err := cf.client()
	if err != nil {
		return err
	}
	return c.Commit(ctx, *group, *offset)
}

func (a *App) resetGroup(ctx context.Context, args []string) error {
	fs := a.flagSet("consumers reset", "consumers reset [flags]")
	cf := addClientFlags(fs)
	group := fs.String("group", "", "consumer group to forget")
	if err := a.parse(fs, args); err != nil {
		return err
	}
	if *group == "" {
		return usagef("--group is required")
	}
	c, err := cf.client()
	if err != nil {
		return err
	}
	return c.ResetGroup(ctx, *group)
}

func (a *App) nack(ctx context.Context, args []string) error {
	fs := a.flagSet("nack", "nack [flags]\n\nCopies the next record of a consumer group into <topic>.dlq and advances the group.")
	cf := addClientFlags(fs)
	group := fs.String("group", "", "consumer group")
	member := fs.String("member", "", "member that holds the group's lease")
	epoch := fs.Uint64("epoch", 0, "epoch of that lease")
	reason := fs.String("reason", "", "why the record was rejected")
	if err := a.parse(fs, args); err != nil {
		return err
	}
	if *group == "" {
		return usagef("--group is required")
	}
	c, err := cf.client()
	if err != nil {
		return err
	}
	off, err := c.Nack(ctx, *group, *member, *epoch, *reason)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(a.Stdout, off)
	return err
}

func (a *App) snapshot(ctx context.Context, args []string) error {
	fs := a.flagSet("snapshot", "snapshot [flags]\n\nWrites a consistent tar of a topic to standard output.")
	cf := addClientFlags(fs)
	if err := a.parse(fs, args); err != nil {
		return err
	}
	c, err := cf.client()
	if err != nil {
		return err
	}
	return c.Snapshot(ctx, a.Stdout)
}

func (a *App) health(ctx context.Context, args []string) error {
	fs := a.flagSet("health", "health [flags]\n\nExits with 0 when the server is running.")
	cf := addClientFlags(fs)
	if err := a.parse(fs, args); err != nil {
		return err
	}
	c, err := cf.client()
	if err != nil {
		return err
	}
	if err := c.Health(ctx); err != nil {
		return err
	}
	_, err = fmt.Fprintln(a.Stdout, "ok")
	return err
}
