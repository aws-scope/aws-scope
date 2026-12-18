package scope

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

type App struct {
	In          io.Reader
	Out, Err    io.Writer
	Version     string
	Interactive bool
	AWS         string
}

func NewApp(in io.Reader, out, err io.Writer) *App {
	interactive := false
	if f, ok := in.(*os.File); ok {
		interactive = term.IsTerminal(int(f.Fd()))
	}
	if v := os.Getenv("CI"); v != "" && v != "false" && v != "0" {
		interactive = false
	}
	return &App{In: in, Out: out, Err: err, Version: "dev", Interactive: interactive, AWS: os.Getenv("AWS_SCOPE_AWS")}
}
func (a *App) Run(args []string) error {
	root := &cobra.Command{Use: "aws-scope", Short: "Scoped AWS access. Native authentication.", SilenceErrors: true, SilenceUsage: true, Version: a.Version}
	root.SetIn(a.In)
	root.SetOut(a.Out)
	root.SetErr(a.Err)
	root.SetArgs(args)
	root.AddCommand(&cobra.Command{Use: "version", Args: cobra.NoArgs, Run: func(c *cobra.Command, args []string) { fmt.Fprintln(a.Out, a.Version) }})
	var listJSON, verbose bool
	list := &cobra.Command{Use: "list", Short: "Explain configured profiles without authenticating", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		c, err := LoadConfig()
		if err != nil {
			return err
		}
		if listJSON {
			return a.json(c.Sorted())
		}
		w := tabwriter.NewWriter(a.Out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "PROFILE\tACCOUNT (CONFIGURED)\tROLE\tAUTHENTICATION\tSOURCE\tMFA\tSESSION")
		for _, p := range c.Sorted() {
			source := p.Source
			if source == "" {
				source = p.SSOSession
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", p.Name, p.Account, p.Role, p.Provider, dash(source), p.MFA, p.Session)
		}
		if err := w.Flush(); err != nil {
			return err
		}
		for _, p := range c.Sorted() {
			for _, warning := range p.Warnings {
				fmt.Fprintf(a.Err, "%s: %s\n", p.Name, warning)
			}
			if verbose {
				a.show(p)
			}
		}
		return nil
	}}
	list.Flags().BoolVar(&listJSON, "json", false, "Output JSON (never includes credentials)")
	list.Flags().BoolVar(&verbose, "verbose", false, "Show source chains and configuration locations")
	root.AddCommand(list)
	profiles := &cobra.Command{Use: "profile", Short: "Understand and create AWS profiles"}
	root.AddCommand(profiles)
	var showJSON bool
	show := &cobra.Command{Use: "show <profile>", Short: "Explain a profile's authentication chain offline", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := LoadConfig()
		if err != nil {
			return err
		}
		p := c.Profiles[args[0]]
		if p == nil {
			return fmt.Errorf("profile %q not found; run aws-scope list", args[0])
		}
		if showJSON {
			return a.json(p)
		}
		a.show(p)
		return nil
	}}
	show.Flags().BoolVar(&showJSON, "json", false, "Output JSON")
	profiles.AddCommand(show)
	profiles.AddCommand(&cobra.Command{Use: "create [name]", Short: "Create a login, SSO or role profile with guided setup", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error { return a.create(args) }})
	var remoteLogin bool
	login := &cobra.Command{Use: "login <profile>", Short: "Authenticate the profile's underlying login or SSO source", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if !a.Interactive {
			return errors.New("login requires an interactive terminal; run aws-scope login <profile> in a terminal")
		}
		c, err := LoadConfig()
		if err != nil {
			return err
		}
		source, err := c.Source(args[0])
		if err != nil {
			return err
		}
		env, err := isolatedEnv(os.Environ(), c, source.Name)
		if err != nil {
			return err
		}
		a.loginContext(c.Profiles[args[0]], source)
		return a.login(source, env, remoteLogin)
	}}
	login.Flags().BoolVar(&remoteLogin, "remote", false, "Show a sign-in URL to open in a chosen browser session (native login only)")
	root.AddCommand(login)
	var all bool
	logout := &cobra.Command{Use: "logout [profile]", Short: "Clear native authentication sessions (not AWS-side revocation)", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if all && len(args) > 0 {
			return errors.New("use a profile or --all, not both")
		}
		if !all && len(args) == 0 {
			return errors.New("provide a profile or --all")
		}
		return a.logout(args, all)
	}}
	logout.Flags().BoolVar(&all, "all", false, "Log out all configured native authentication sources")
	root.AddCommand(logout)
	var statusJSON bool
	status := &cobra.Command{Use: "status [profile]", Short: "Verify identity without interactive login (may refresh credentials)", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error { return a.status(args, statusJSON) }}
	status.Flags().BoolVar(&statusJSON, "json", false, "Output JSON")
	root.AddCommand(status)
	var mode, explicitEnv, noLogin, quiet bool
	var shell string
	execute := &cobra.Command{Use: "exec <profile> [options] [-- command [args...]]", Short: "Run a command or shell in an isolated AWS context", Args: cobra.MinimumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if mode && explicitEnv {
			return errors.New("--env and --profile-only conflict")
		}
		// Commands must follow -- so wrapper flags cannot swallow child arguments.
		if len(args) > 1 && cmd.ArgsLenAtDash() != 1 {
			return errors.New("place the child command after --")
		}
		if shell != "" && len(args) > 1 {
			return errors.New("--shell is only valid without a command")
		}
		return a.execute(args[0], args[1:], mode, noLogin, quiet, shell)
	}}
	execute.Flags().BoolVar(&mode, "profile-only", false, "Use native profile credentials and refresh")
	execute.Flags().BoolVar(&explicitEnv, "env", false, "Export temporary credentials to the child (default)")
	execute.Flags().BoolVar(&noLogin, "no-login", false, "Never start interactive authentication")
	execute.Flags().BoolVar(&quiet, "quiet", false, "Suppress informational output")
	execute.Flags().StringVar(&shell, "shell", "", "Interactive shell executable")
	root.AddCommand(execute)
	complete := func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		c, err := LoadConfig()
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		names := []string{}
		for _, p := range c.Sorted() {
			if strings.HasPrefix(p.Name, toComplete) {
				names = append(names, p.Name)
			}
		}
		return names, cobra.ShellCompDirectiveNoFileComp
	}
	for _, cmd := range []*cobra.Command{show, execute, status, logout} {
		cmd.ValidArgsFunction = complete
	}
	return root.Execute()
}
func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
func (a *App) json(v any) error {
	e := json.NewEncoder(a.Out)
	e.SetIndent("", "  ")
	return e.Encode(v)
}
func (a *App) show(p *Profile) {
	fmt.Fprintf(a.Out, "Profile: %s\n  Account (configured, unverified): %s\n  Role (configured): %s\n  Authentication: %s\n  Source chain: %s\n  SSO session: %s\n  MFA: %s\n  Region: %s\n  Session: %s\n  Files: %s\n  Dependent profiles: %s\n", p.Name, p.Account, p.Role, p.Provider, strings.Join(p.Chain, " -> "), dash(p.SSOSession), p.MFA, dash(p.Region), p.Session, strings.Join(p.Files, ", "), dash(strings.Join(p.Dependents, ", ")))
	for _, detail := range p.MFADetails {
		fmt.Fprintln(a.Out, "  MFA device (configured):", detail)
	}
	for _, w := range p.Warnings {
		fmt.Fprintln(a.Out, "  Warning:", w)
	}
}
