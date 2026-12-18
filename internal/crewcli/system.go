package crewcli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"crew-services/internal/board"
	"crew-services/internal/fabricclient"
)

// crew-system lets a script outside any session (a timer, a cron job, a CI
// hook on this box) send crew mail and write on crew-board as its own
// producer, system/<name>. It registers the fabric adapter system-<name> for
// a short lease, binds system/<name> to it, and submits. Nothing drives that
// address, so a reply to it is never delivered, and on the board it never
// follows a thread or gets notices.

const SystemUsage = `usage:
  crew-system --name NAME send [--policy P] [--op ID] --to ADDRESS TEXT...|-
  crew-system --name NAME board new|reply|boards|threads|search ARGS...

NAME (or CREW_SYSTEM_NAME) is the script's name; it writes as system/NAME.
Pass a stable --op on a job that may run twice, so a retry is not sent twice.
Text "-" or none reads the message from stdin.`

var systemName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)

// systemBoardCommands are the board commands a script may run: it writes and
// looks around, but keeps no read state and follows nothing.
var systemBoardCommands = map[string]bool{"new": true, "reply": true, "boards": true, "threads": true, "search": true}

// SystemMain runs crew-system.
func SystemMain(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	name := os.Getenv("CREW_SYSTEM_NAME")
	for len(args) > 0 && strings.HasPrefix(args[0], "--name") {
		switch {
		case strings.HasPrefix(args[0], "--name="):
			name, args = strings.TrimPrefix(args[0], "--name="), args[1:]
		case len(args) > 1:
			name, args = args[1], args[2:]
		default:
			args = args[1:]
		}
	}
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" {
		fmt.Fprintln(stderr, SystemUsage)
		return 2
	}
	if driver, harness := agentDriver(); driver != "" {
		fmt.Fprintf(stderr, "crew-system is for scripts outside any session; this is a %s session, so use `%s %s ...`\n", harness, driver, args[0])
		return 2
	}
	if !systemName.MatchString(name) {
		fmt.Fprintln(stderr, "--name is required: lowercase letters, digits and dashes, for example tales-canary")
		return 2
	}
	if strings.HasPrefix(name, "crew-") {
		fmt.Fprintln(stderr, "names starting with crew- belong to the crew services themselves")
		return 2
	}
	client, err := fabricclient.New(FabricURL())
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	p := &SystemProducer{Fabric: client, Name: name}
	switch args[0] {
	case "send":
		return systemSend(ctx, p, args[1:], stdin, stdout, stderr)
	case "board":
		if len(args) < 2 || !systemBoardCommands[args[1]] {
			fmt.Fprintln(stderr, "crew-system board runs new, reply, boards, threads or search")
			return 2
		}
		if err := p.Open(ctx); err != nil {
			fmt.Fprintln(stderr, "crew-system:", err)
			return 1
		}
		boardArgs := append([]string(nil), args[2:]...)
		for i, a := range boardArgs {
			if a == "--op" {
				boardArgs[i] = "--operation-id"
			}
		}
		parsed, err := parseBoardArgs(boardArgs)
		if err != nil {
			fmt.Fprintf(stderr, "board %s: %v\n", args[1], err)
			return 2
		}
		if parsed.as != "" || parsed.person != "" {
			fmt.Fprintln(stderr, "crew-system writes only as system/"+name+": --as and --person do not apply")
			return 2
		}
		parsed.noSubscribe = true
		b := boardCLI{ctx: ctx, base: BoardURL(), system: p.Address(), args: parsed, stdin: stdin, stdout: stdout, stderr: stderr, command: args[1]}
		return b.run()
	}
	fmt.Fprintf(stderr, "crew-system: unknown command %q\n%s\n", args[0], SystemUsage)
	return 2
}

func systemSend(ctx context.Context, p *SystemProducer, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var to, policy, op string
	var text []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		value := func() string {
			if i+1 < len(args) {
				i++
				return args[i]
			}
			return ""
		}
		switch {
		case a == "--to":
			to = value()
		case a == "--policy":
			policy = value()
		case a == "--op":
			op = value()
		case strings.HasPrefix(a, "--to="):
			to = strings.TrimPrefix(a, "--to=")
		case strings.HasPrefix(a, "--policy="):
			policy = strings.TrimPrefix(a, "--policy=")
		case strings.HasPrefix(a, "--op="):
			op = strings.TrimPrefix(a, "--op=")
		default:
			text = append(text, a)
		}
	}
	body := strings.Join(text, " ")
	if body == "" || body == "-" {
		data, err := io.ReadAll(io.LimitReader(stdin, 256*1024))
		if err != nil {
			fmt.Fprintln(stderr, "read message:", err)
			return 1
		}
		body = string(data)
	}
	if strings.TrimSpace(body) == "" {
		fmt.Fprintln(stderr, "empty message")
		return 2
	}
	sessions, _ := Who(ctx, DriverURLs)
	address, err := Resolve(to, sessions)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if op == "" {
		op = fmt.Sprintf("%d", time.Now().UnixNano())
	}
	message, err := p.Send(ctx, address, body, policy, op)
	if err != nil {
		fmt.Fprintln(stderr, "send:", err)
		return 1
	}
	fmt.Fprintf(stdout, "sent %s from %s to %s\n", message.MessageID, message.SenderAddress, address)
	return 0
}

// SystemFabric is the part of the fabric client a system producer uses.
type SystemFabric interface {
	Register(ctx context.Context, adapterID, instanceID string, duration time.Duration) (fabricclient.Lease, error)
	Resolve(ctx context.Context, address string) (fabricclient.Binding, error)
	Bind(ctx context.Context, address string, request fabricclient.BindRequest) (fabricclient.Binding, error)
	Submit(ctx context.Context, request fabricclient.MessageRequest) (fabricclient.SubmittedMessage, error)
}

// SystemProducer is a script's identity in the fabric for one run.
type SystemProducer struct {
	Fabric SystemFabric
	Name   string
	lease  fabricclient.Lease
}

func (p *SystemProducer) Address() string { return "system/" + p.Name }
func (p *SystemProducer) adapter() string { return board.SystemAdapter(p.Address()) }

// Open takes the producer's lease and binds its address to it. The instance
// is the adapter itself, so the next run takes the lease over at once.
func (p *SystemProducer) Open(ctx context.Context) error {
	lease, err := p.Fabric.Register(ctx, p.adapter(), p.adapter(), 2*time.Minute)
	if err != nil {
		return fmt.Errorf("register %s with the fabric: %w", p.adapter(), err)
	}
	p.lease = lease
	request := fabricclient.BindRequest{ActorAdapterID: p.adapter(), LeaseToken: lease.LeaseToken, AdapterID: p.adapter(), TargetRef: p.adapter(), Capabilities: []string{}}
	binding, err := p.Fabric.Resolve(ctx, p.Address())
	switch {
	case err == nil && binding.Bound && binding.AdapterID == p.adapter():
		return nil
	case err == nil && binding.Bound:
		return fmt.Errorf("%s is bound to adapter %s, not %s", p.Address(), binding.AdapterID, p.adapter())
	case err == nil:
		revision := binding.Revision
		request.ExpectedRevision = &revision
	case !isNotFound(err):
		return fmt.Errorf("resolve %s: %w", p.Address(), err)
	}
	if _, err := p.Fabric.Bind(ctx, p.Address(), request); err != nil {
		return fmt.Errorf("bind %s: %w", p.Address(), err)
	}
	return nil
}

// Send submits one message. A lease fenced by an overlapping run of the same
// script is taken back once.
func (p *SystemProducer) Send(ctx context.Context, to, body, policy, op string) (fabricclient.Message, error) {
	var last error
	for attempt := 0; attempt < 2; attempt++ {
		if err := p.Open(ctx); err != nil {
			return fabricclient.Message{}, err
		}
		result, err := p.Fabric.Submit(ctx, fabricclient.MessageRequest{ProducerID: p.adapter(), LeaseToken: p.lease.LeaseToken, OperationID: p.Address() + "/" + op, SenderAddress: p.Address(), RecipientAddress: to, Body: body, ActivationPolicy: policy, TTL: "24h"})
		if err == nil {
			return result.Message, nil
		}
		last = err
		if code := fabricclient.Code(err); code != "lease_expired" && code != "lease_fenced" {
			break
		}
	}
	return fabricclient.Message{}, last
}

func isNotFound(err error) bool {
	var httpErr *fabricclient.HTTPError
	return fabricclient.Code(err) == "not_found" || errors.As(err, &httpErr) && httpErr.Status == 404
}
