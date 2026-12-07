// Command swarm 提供声明式 Docker Swarm + Traefik v3 零停机部署与 Envoy 风格远程任务 CLI（通过 go tool swarm 调用）。
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/runforyou-ai/laravel-go-swarm/deploy"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if err := run(ctx, os.Args[1:], deploy.NewDeployer(), os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, d *deploy.Deployer, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		printUsage(stdout)
		return nil
	}

	subcmd := args[0]
	rest := args[1:]
	switch subcmd {
	case "init":
		return runInit(ctx, rest, d, stdout, stderr)
	case "build":
		return runBuild(ctx, rest, d, stdout, stderr)
	case "deploy":
		return runDeploy(ctx, rest, d, stdout, stderr)
	case "render":
		return runRender(rest, stdout, stderr)
	case "status":
		return runStatus(ctx, rest, d, stdout, stderr)
	case "logs":
		return runLogs(ctx, rest, d, stderr)
	case "rollback":
		return runRollback(ctx, rest, d, stdout, stderr)
	case "run":
		return runTask(ctx, rest, d, stdout, stderr)
	case "tasks":
		return runTasks(rest, stdout, stderr)
	default:
		printUsage(stderr)
		return fmt.Errorf("unknown subcommand %q", subcmd)
	}
}

type commonFlags struct {
	configPath string
	targetsDir string
	target     string
	format     string
}

func registerCommonFlags(fs *flag.FlagSet, c *commonFlags, withTarget, withFormat bool) {
	fs.StringVar(&c.configPath, "config", "", "Path to swarm.yaml")
	fs.StringVar(&c.configPath, "c", "", "Path to swarm.yaml (shorthand)")
	if withTarget {
		fs.StringVar(&c.targetsDir, "targets-dir", "", "Override targets directory")
		fs.StringVar(&c.target, "target", "", "Target environment name")
		fs.StringVar(&c.target, "t", "", "Target environment name (shorthand)")
	}
	if withFormat {
		fs.StringVar(&c.format, "format", "text", "Output format: text or json")
	} else {
		c.format = "text"
	}
}

func validateFormat(format string) error {
	if format != "text" && format != "json" {
		return fmt.Errorf("invalid --format %q: expected text or json", format)
	}
	return nil
}

func runInit(ctx context.Context, args []string, d *deploy.Deployer, stdout, stderr io.Writer) error {
	var common commonFlags

	fs := newFlagSet("init", stderr)
	registerCommonFlags(fs, &common, true, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := validateFormat(common.format); err != nil {
		return err
	}

	cfg, err := deploy.Load(common.configPath, common.targetsDir, common.target)
	if err != nil {
		return err
	}
	res, err := d.InitHost(ctx, cfg)
	if err != nil {
		return err
	}
	if common.format == "json" {
		return writeJSON(stdout, res)
	}
	_, err = fmt.Fprintf(stdout, "Initialized Swarm and Traefik on %s (network=%s)\n", res.Host, res.Network)
	return err
}

func runBuild(ctx context.Context, args []string, d *deploy.Deployer, stdout, stderr io.Writer) error {
	var common commonFlags

	fs := newFlagSet("build", stderr)
	registerCommonFlags(fs, &common, true, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := validateFormat(common.format); err != nil {
		return err
	}

	cfg, err := deploy.Load(common.configPath, common.targetsDir, common.target)
	if err != nil {
		return err
	}
	res, err := d.Build(ctx, cfg)
	if err != nil {
		return err
	}
	if common.format == "json" {
		return writeJSON(stdout, res)
	}
	_, err = fmt.Fprintln(stdout, res.Image)
	return err
}

func runDeploy(ctx context.Context, args []string, d *deploy.Deployer, stdout, stderr io.Writer) error {
	var common commonFlags
	var opts deploy.DeployOptions

	fs := newFlagSet("deploy", stderr)
	registerCommonFlags(fs, &common, true, true)
	fs.StringVar(&opts.Image, "image", "", "Deploy an explicit image reference directly")
	fs.BoolVar(&opts.SkipHooks, "skip-hooks", false, "Skip pre_deploy and post_deploy hooks")
	fs.BoolVar(&opts.SkipHealth, "skip-health", false, "Skip public health URL verification")
	fs.BoolVar(&opts.DryRun, "dry-run", false, "Render deployment plan only")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := validateFormat(common.format); err != nil {
		return err
	}

	cfg, err := deploy.Load(common.configPath, common.targetsDir, common.target)
	if err != nil {
		return err
	}
	res, err := d.Deploy(ctx, cfg, opts)
	if err != nil {
		return err
	}
	if common.format == "json" {
		return writeJSON(stdout, res)
	}
	if res.DryRun {
		_, err = fmt.Fprint(stdout, res.StackYAML)
		return err
	}
	_, err = fmt.Fprintf(stdout, "Deployed %s (%s) -> %s\n", res.Stack, res.Target, res.Image)
	return err
}

func runRender(args []string, stdout, stderr io.Writer) error {
	var common commonFlags
	var traefik bool
	var imageRef string
	var secretName string

	fs := newFlagSet("render", stderr)
	registerCommonFlags(fs, &common, true, false)
	fs.BoolVar(&traefik, "traefik", false, "Render Traefik edge stack YAML")
	fs.StringVar(&imageRef, "image", "", "Override rendered container image")
	fs.StringVar(&secretName, "secret", "", "Override Swarm secret name")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := deploy.Load(common.configPath, common.targetsDir, common.target)
	if err != nil {
		return err
	}
	if traefik {
		out, err := deploy.RenderTraefik(cfg)
		if err != nil {
			return err
		}
		_, err = fmt.Fprint(stdout, out)
		return err
	}

	if imageRef == "" {
		imageRef = cfg.App.Image + ":preview"
	}
	if secretName == "" && cfg.Target.EnvFile != "" {
		if raw, err := os.ReadFile(cfg.Target.EnvFile); err == nil {
			sum := sha256.Sum256(raw)
			secretName = fmt.Sprintf("%s_env_%s", cfg.Target.Stack, hex.EncodeToString(sum[:4]))
		}
	}
	out, err := deploy.RenderStack(cfg, imageRef, secretName)
	if err != nil {
		return err
	}
	_, err = fmt.Fprint(stdout, out)
	return err
}

func runStatus(ctx context.Context, args []string, d *deploy.Deployer, stdout, stderr io.Writer) error {
	var common commonFlags

	fs := newFlagSet("status", stderr)
	registerCommonFlags(fs, &common, true, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := validateFormat(common.format); err != nil {
		return err
	}

	cfg, err := deploy.Load(common.configPath, common.targetsDir, common.target)
	if err != nil {
		return err
	}
	res, err := d.Status(ctx, cfg)
	if err != nil {
		return err
	}
	if common.format == "json" {
		return writeJSON(stdout, res)
	}

	w := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "SERVICE\tMODE\tREPLICAS\tIMAGE")
	for _, svc := range res.Services {
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", svc.Name, svc.Mode, svc.Replicas, svc.Image)
	}
	if len(res.Tasks) > 0 {
		_, _ = fmt.Fprintln(w, "\nTASK\tNODE\tDESIRED\tCURRENT\tERROR")
		for _, task := range res.Tasks {
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", task.Name, task.Node, task.DesiredState, task.CurrentState, task.Error)
		}
	}
	return w.Flush()
}

func runLogs(ctx context.Context, args []string, d *deploy.Deployer, stderr io.Writer) error {
	var common commonFlags
	var tail int
	var follow bool

	fs := newFlagSet("logs", stderr)
	registerCommonFlags(fs, &common, true, false)
	fs.IntVar(&tail, "tail", 100, "Number of lines to show from the end of logs")
	fs.BoolVar(&follow, "follow", false, "Follow log output")
	fs.BoolVar(&follow, "F", false, "Follow log output (shorthand)")

	flagArgs, posArgs := splitLeadingFlags(fs, args)
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	posArgs = append(posArgs, fs.Args()...)
	if len(posArgs) > 1 {
		return fmt.Errorf("logs accepts at most one service argument, got %v", posArgs)
	}
	service := ""
	if len(posArgs) == 1 {
		service = posArgs[0]
	}

	cfg, err := deploy.Load(common.configPath, common.targetsDir, common.target)
	if err != nil {
		return err
	}
	return d.Logs(ctx, cfg, service, tail, follow)
}

func runRollback(ctx context.Context, args []string, d *deploy.Deployer, stdout, stderr io.Writer) error {
	var common commonFlags

	fs := newFlagSet("rollback", stderr)
	registerCommonFlags(fs, &common, true, true)
	flagArgs, posArgs := splitLeadingFlags(fs, args)
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	posArgs = append(posArgs, fs.Args()...)
	if err := validateFormat(common.format); err != nil {
		return err
	}
	if len(posArgs) > 1 {
		return fmt.Errorf("rollback accepts at most one service argument, got %v", posArgs)
	}
	service := ""
	if len(posArgs) == 1 {
		service = posArgs[0]
	}

	cfg, err := deploy.Load(common.configPath, common.targetsDir, common.target)
	if err != nil {
		return err
	}
	res, err := d.Rollback(ctx, cfg, service)
	if err != nil {
		return err
	}
	if common.format == "json" {
		return writeJSON(stdout, res)
	}
	_, err = fmt.Fprintf(stdout, "Rolled back %s\n", strings.Join(res.Services, ", "))
	return err
}

func runTask(ctx context.Context, args []string, d *deploy.Deployer, stdout, stderr io.Writer) error {
	var common commonFlags
	var imageRef string

	fs := newFlagSet("run", stderr)
	registerCommonFlags(fs, &common, true, true)
	fs.StringVar(&imageRef, "image", "", "Override image used for container tasks")

	flagArgs, posArgs := splitLeadingFlags(fs, args)
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	posArgs = append(posArgs, fs.Args()...)
	if err := validateFormat(common.format); err != nil {
		return err
	}
	if len(posArgs) == 0 {
		return errors.New("usage: swarm run <task-or-story> -t <target> [-- extra args]")
	}

	cfg, err := deploy.Load(common.configPath, common.targetsDir, common.target)
	if err != nil {
		return err
	}
	res, err := d.RunTask(ctx, cfg, posArgs[0], deploy.RunTaskOptions{
		Image: imageRef,
		Args:  posArgs[1:],
	})
	if err != nil {
		return err
	}
	if common.format == "json" {
		return writeJSON(stdout, res)
	}
	_, err = fmt.Fprintf(stdout, "Completed %s %s (%s)\n", res.Kind, res.Name, strings.Join(res.Steps, " -> "))
	return err
}

func runTasks(args []string, stdout, stderr io.Writer) error {
	var common commonFlags

	fs := newFlagSet("tasks", stderr)
	registerCommonFlags(fs, &common, false, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := validateFormat(common.format); err != nil {
		return err
	}

	app, _, err := deploy.LoadApp(common.configPath)
	if err != nil {
		return err
	}
	if common.format == "json" {
		return writeJSON(stdout, map[string]any{
			"app":     app.App,
			"tasks":   app.Tasks,
			"stories": app.Stories,
		})
	}

	w := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "TASK\tTYPE\tDESCRIPTION")
	for _, name := range slices.Sorted(maps.Keys(app.Tasks)) {
		task := app.Tasks[name]
		kind := "container"
		if strings.TrimSpace(task.Shell) != "" {
			kind = "shell"
		} else if strings.TrimSpace(task.Local) != "" {
			kind = "local"
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\n", name, kind, task.Description)
	}
	if len(app.Stories) > 0 {
		_, _ = fmt.Fprintln(w, "\nSTORY\tTASKS")
		for _, name := range slices.Sorted(maps.Keys(app.Stories)) {
			_, _ = fmt.Fprintf(w, "%s\t%s\n", name, strings.Join(app.Stories[name], " -> "))
		}
	}
	return w.Flush()
}

func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

// splitLeadingFlags 允许在位置参数前后混写已注册的 flag，遇到 "--" 后全部归入位置参数。
func splitLeadingFlags(fs *flag.FlagSet, args []string) (flagArgs, posArgs []string) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			posArgs = append(posArgs, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			posArgs = append(posArgs, arg)
			continue
		}

		name := strings.TrimLeft(arg, "-")
		hasEq := false
		if k, _, ok := strings.Cut(name, "="); ok {
			name = k
			hasEq = true
		}

		flagArgs = append(flagArgs, arg)
		if hasEq {
			continue
		}
		if f := fs.Lookup(name); f != nil {
			if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok || !bf.IsBoolFlag() {
				if i+1 < len(args) {
					i++
					flagArgs = append(flagArgs, args[i])
				}
			}
		}
	}
	return flagArgs, posArgs
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, `Usage: swarm <command> [flags]

Commands:
  init       Initialize Swarm, overlay network, and Traefik v3 edge stack
  build      Build image (direct local-build+remote-assemble or registry push) and print tag
  deploy     Build image (or use --image), sync secret, run hooks, and deploy Swarm stack
  render     Print rendered Swarm stack.yml (or --traefik) to stdout
  status     Show Swarm stack services and tasks
  logs       Stream or print Swarm service logs (-F to follow, --tail N)
  rollback   Roll back one service or all stack services
  run        Run an Envoy-style task or story defined in swarm.yaml
  tasks      List tasks and stories configured in swarm.yaml`)
}
