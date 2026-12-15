package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/steveyegge/beads/internal/bdproute"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// bd bdp explain: what bd would send for one command line of its five core
// commands on a BDP service, by the routing design in gastownhall/bdp#737:
// a Core primitive, a standard-library operation, an issue operation, or a
// refusal. It sends nothing but the two discovery reads.

var bdpExplainCmd = &cobra.Command{
	Use:   "explain <show|list|create|update|delete> [that command's arguments and flags]",
	Short: "explain: what bd would send for a show, list, create, update or delete, and why",
	Long: `explain: what one bd show, list, create, update or delete command line
would send to a BDP service, and why. It reads the service's capabilities
and its reflected operations, and sends nothing else: the command itself is
never run.

It prints the service as bd sees it, the command line as a plan of steps
(each with what it needs: a primitive, a standard-library operation, the
issue package), and the route: the one request bd would send, or why bd
would refuse (exit 3). One command is one request, so a command line no
single request can carry is refused, never split.

A service that hosts only bd's as-built package (bd serve) takes every
command through it, as today.

This is the routing design under review in gastownhall/bdp#737. The five
commands themselves do not use it yet.

Everything after the command name belongs to that command, so explain's own
flags (--scope, --output-mode) go before it.

Exit status: 0 the explanation was printed, whether or not bd would send
the command; 5 bd could not read the command line or reach the service.

Examples:
  bd bdp explain show bd-12
  bd bdp explain update bd-12 --status closed --title "New title"
  bd bdp explain list --status open --sort priority
  bd bdp explain --scope https://example.com/bdp delete bd-12 bd-13 --force
  bd bdp explain --output-mode json create "A title" --labels bug`,
	Args:          cobra.MinimumNArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	Annotations:   map[string]string{skipStoreAnnotation: "1"},
	RunE: func(cmd *cobra.Command, args []string) error {
		mode, err := bdpOutputMode(cmd)
		if err != nil {
			return bdpLocalError("%v", err)
		}
		flags, ids, err := explainCommandLine(args[0], args[1:])
		if err != nil {
			return bdpLocalError("%v", err)
		}
		plan, err := bdproute.BuildPlan(args[0], flags, ids)
		if err != nil {
			return bdpLocalError("%v", err)
		}
		conn, serverURL, err := dialBDPScope(bdpScopeFlag)
		if err != nil {
			return err
		}
		profile, err := explainProfile(context.Background(), conn, serverURL)
		if err != nil {
			return bdpLocalError("%v", err)
		}
		profile.ListAsOperation = routedListAsOperation()
		line := explainLine(args)
		if err := explainPrint(os.Stdout, mode, line, profile, plan, bdproute.Choose(plan, profile)); err != nil {
			return bdpLocalError("printing the explanation: %v", err)
		}
		return nil
	},
}

// explainLine is the command line as the user would type it: an argument
// with a space or a quote in it is quoted.
func explainLine(args []string) string {
	words := []string{"bd"}
	for _, a := range args {
		if a == "" || strings.ContainsAny(a, " \t\n\"'") {
			a = fmt.Sprintf("%q", a)
		}
		words = append(words, a)
	}
	return strings.Join(words, " ")
}

// explainCommands are the routed commands' real definitions, whose flags
// explain reads a command line with.
func explainCommands() map[string]*cobra.Command {
	return map[string]*cobra.Command{
		"show": showCmd, "list": listCmd, "create": createCmd, "update": updateCmd, "delete": deleteCmd,
		"history": historyCmd, "query": queryCmd, "export": exportCmd,
	}
}

// explainFlag stands in for one real flag while explain parses a command
// line: it records what was given and sets nothing.
type explainFlag struct {
	typ  string
	vals []string
}

func (f *explainFlag) String() string     { return "" }
func (f *explainFlag) Set(v string) error { f.vals = append(f.vals, v); return nil }
func (f *explainFlag) Type() string       { return f.typ }

// explainCommandLine reads args as command's own command line: the flags of
// that command it sets (long names, no dashes; a global flag is not one),
// and how many resource ids it names. The real command's flag variables are
// not touched.
func explainCommandLine(command string, args []string) (flags []string, ids int, err error) {
	real, ok := explainCommands()[command]
	if !ok {
		return nil, 0, fmt.Errorf("explain takes one of %s, not %q", strings.Join(bdproute.CommandNames(), ", "), command)
	}
	shadow := pflag.NewFlagSet(command, pflag.ContinueOnError)
	shadow.SetOutput(io.Discard)
	own := map[string]*explainFlag{}
	mirror := func(local bool) func(*pflag.Flag) {
		return func(f *pflag.Flag) {
			if shadow.Lookup(f.Name) != nil {
				return
			}
			v := &explainFlag{typ: f.Value.Type()}
			shadow.VarPF(v, f.Name, f.Shorthand, "").NoOptDefVal = f.NoOptDefVal
			if local && f.Name != "help" {
				own[f.Name] = v
			}
		}
	}
	real.LocalFlags().VisitAll(mirror(true))
	real.InheritedFlags().VisitAll(mirror(false))
	if err := shadow.Parse(args); err != nil {
		return nil, 0, fmt.Errorf("bd %s: %v", command, err)
	}
	shadow.Visit(func(f *pflag.Flag) {
		if _, ok := own[f.Name]; ok {
			flags = append(flags, f.Name)
		}
	})

	positional := shadow.NArg()
	switch command {
	case "create":
		// The positional argument is the title.
		if positional > 0 && len(own["title"].vals) == 0 {
			flags = append(flags, "title")
		}
		return flags, 0, nil
	case "list":
		return flags, 0, nil
	case "show":
		ids = positional + len(own["id"].vals)
	case "delete":
		ids = positional
		for _, file := range own["from-file"].vals {
			fromFile, err := readIssueIDsFromFile(file)
			if err != nil {
				return nil, 0, fmt.Errorf("--from-file: %v", err)
			}
			ids += len(fromFile)
		}
	default:
		ids = positional
	}
	// With no id, bd resolves one itself (the last one touched, or the
	// actor's current issue): the command still acts on one resource.
	if ids == 0 {
		ids = 1
	}
	return flags, ids, nil
}

// explainProfile reads what routing depends on from the service: its Core
// capabilities, and the operations it reflects. A service with no reflect
// is profiled without one.
func explainProfile(ctx context.Context, conn *httpclient.Conn, serverURL string) (bdproute.Profile, error) {
	core, err := conn.CoreCapabilities(ctx)
	if err != nil {
		return bdproute.Profile{}, err
	}
	res, err := conn.Call(ctx, reflectOp, []wire.CallArgument{{Name: "memberType", Value: "operation"}})
	if err != nil {
		return bdproute.Profile{}, err
	}
	if res.Kind != "success" {
		return bdproute.NewProfile(serverURL, core, false, nil), nil
	}
	var o struct {
		Value []reflectedMember `json:"value"`
	}
	if err := json.Unmarshal(res.Outcome, &o); err != nil {
		return bdproute.Profile{}, fmt.Errorf("%s at %s answered a value that is not a list of package members: %v", reflectOp, serverURL, err)
	}
	members := make([]bdproute.Member, 0, len(o.Value))
	for _, m := range o.Value {
		members = append(members, bdproute.Member{Authority: m.PackageAuthority.ID, Name: m.MemberName})
	}
	return bdproute.NewProfile(serverURL, core, true, members), nil
}

// explainPrint writes the explanation in the output mode.
func explainPrint(w io.Writer, mode, line string, profile bdproute.Profile, plan bdproute.Plan, rt bdproute.Route) error {
	if mode != "text" {
		raw, err := json.Marshal(struct {
			Command string           `json:"command"`
			Service bdproute.Profile `json:"service"`
			Plan    bdproute.Plan    `json:"plan"`
			Route   bdproute.Route   `json:"route"`
		}{line, profile, plan, rt})
		if err != nil {
			return err
		}
		return bdpPrint(w, mode, raw, false)
	}

	list := func(items []string) string {
		if len(items) == 0 {
			return "(none)"
		}
		return strings.Join(items, ", ")
	}
	reflect := "no"
	if profile.Reflect {
		reflect = "yes"
	}
	fmt.Fprintf(w, "%s\n\nService  %s\n", line, profile.Service)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "  primitives\t%s\n", list(profile.Primitives))
	fmt.Fprintf(tw, "  reflect\t%s\n", reflect)
	fmt.Fprintf(tw, "  issue model\t%s\n", profile.Model)
	fmt.Fprintf(tw, "  stdlib operations\t%s\n", list(profile.Stdlib))
	fmt.Fprintf(tw, "  issue operations\t%s\n", list(profile.Issue))
	if err := tw.Flush(); err != nil {
		return err
	}

	fmt.Fprintf(w, "\nPlan\n")
	tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, s := range plan.Steps {
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", s.Kind, strings.Join(s.Flags, " "), s.Class.Label(), s.Why)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if len(plan.Unknown) > 0 {
		fmt.Fprintf(w, "  no rule for: --%s\n", strings.Join(plan.Unknown, " --"))
	}

	fmt.Fprintf(w, "\nRoute\n")
	if len(rt.Refused) > 0 {
		fmt.Fprintf(w, "  refused (bd would exit %d)\n", bdpExitNotSupported)
		for _, r := range rt.Refused {
			fmt.Fprintf(w, "    %s\n", r)
		}
		return nil
	}
	fmt.Fprintf(w, "  %s\n", rt.Carrier)
	for _, note := range rt.With {
		fmt.Fprintf(w, "    %s\n", note)
	}
	return nil
}

func init() {
	// Everything after the command name is that command's, not explain's.
	bdpExplainCmd.Flags().SetInterspersed(false)
	bdpCmd.AddCommand(bdpExplainCmd)
}
