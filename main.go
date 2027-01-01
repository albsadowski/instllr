package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/urfave/cli/v2"
)

//go:embed templates
var templates embed.FS

type Service struct {
	Owner string `json:"owner"`
	Repo  string `json:"repo"`
	Tag   string `json:"tag"`
}

func (s *Service) String() string {
	return fmt.Sprintf("%s/%s:%s", s.Owner, s.Repo, s.Tag)
}

type Command int

const (
	Install Command = iota
	Uninstall
)

var (
	commands = map[string]Command{
		"install":   Install,
		"uninstall": Uninstall,
	}
)

func parseArgs(args cli.Args) (Command, *Service, error) {
	if args.Len() > 2 || args.Len() == 0 {
		return 0, nil, errors.New("one or two arguments expected")
	}

	c, ok := commands[strings.ToLower(args.First())]
	if !ok {
		return 0, nil, fmt.Errorf("invalid command: %s", args.First())
	}
	if c != Install {
		return c, nil, nil
	}

	source, tag, tagged := strings.Cut(args.Get(1), ":")
	if !tagged {
		tag = "latest"
	}
	s, err := parseSource(source)
	if err != nil || strings.Contains(tag, ":") {
		return 0, nil, fmt.Errorf("invalid argument: %s", args.Get(1))
	}
	s.Tag = tag
	return c, s, nil
}

// readEnvFile keeps the historical format: one assignment per line. Comments
// were always ignored by systemd.
func readEnvFile(path string) ([]string, error) {
	bs, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("error reading app env file: %w", err)
	}
	var env []string
	for _, line := range strings.Split(string(bs), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && line[0] != '#' && line[0] != ';' {
			env = append(env, line)
		}
	}
	return env, nil
}

// unquoteEnv accepts the KEY="value" and "KEY=value" spellings that systemd
// used to unquote when lines were copied into the unit verbatim.
func unquoteEnv(e string) string {
	unquote := func(s string) string {
		if len(s) < 2 || s[0] != s[len(s)-1] || s[0] != '"' && s[0] != '\'' {
			return s
		}
		inner := s[1 : len(s)-1]
		if s[0] == '"' {
			inner = strings.NewReplacer(`\\`, `\`, `\"`, `"`).Replace(inner)
		}
		return inner
	}
	e = unquote(e)
	key, value, ok := strings.Cut(e, "=")
	if !ok {
		return e
	}
	return key + "=" + unquote(value)
}

func newApp() *cli.App { return newAppWith(defaultSystem()) }

func newAppWith(sys *System) *cli.App {
	var host string
	var serverNames cli.StringSlice
	var name string
	var upstreamHost string
	var upstreamPort int
	var appEnv cli.StringSlice
	var appEnvFile string
	var assetName string
	var ws bool
	var tmpDirBase string

	// The install flags sit before the command. They mean nothing to the
	// declarative commands, so passing one there is a mistake worth reporting.
	declarative := func(run func(*cli.Context) error) cli.ActionFunc {
		return func(ctx *cli.Context) error {
			for _, c := range ctx.Lineage()[1:] {
				if c.Command == nil {
					continue
				}
				if set := c.LocalFlagNames(); len(set) > 0 {
					return fmt.Errorf("--%s does not apply to %s; set it in the infra repository", set[0], ctx.Command.Name)
				}
			}
			if ctx.Args().Present() {
				return fmt.Errorf("unexpected argument %q", ctx.Args().First())
			}
			return run(ctx)
		}
	}
	configFlag := &cli.StringFlag{Name: "config", Usage: "bootstrap config `PATH`", Value: defaultConfigPath}

	app := &cli.App{
		Name:  "instllr",
		Usage: "install a service",
		UsageText: "instllr [global options] install OWNER/REPO[:TAG]\n" +
			"instllr [global options] uninstall\n" +
			"instllr doctor|plan|sync [command options]",
		Commands: []*cli.Command{
			{
				Name:  "doctor",
				Usage: "check prerequisites and access without changing anything",
				Flags: []cli.Flag{configFlag},
				Action: declarative(func(ctx *cli.Context) error {
					return sys.doctor(ctx.Context, ctx.String("config"))
				}),
			},
			{
				Name:  "plan",
				Usage: "fetch the infra repository and show what sync would do",
				Flags: []cli.Flag{configFlag, &cli.StringSliceFlag{Name: "adopt", Usage: "preview the adoption of a legacy `APP`"}},
				Action: declarative(func(ctx *cli.Context) error {
					return sys.sync(ctx.Context, syncOptions{config: ctx.String("config"), adopt: ctx.StringSlice("adopt"), dryRun: true})
				}),
			},
			{
				Name:  "sync",
				Usage: "fetch the infra repository and apply this host's apps",
				Flags: []cli.Flag{configFlag, &cli.StringSliceFlag{Name: "adopt", Usage: "take over `APP`, previously installed with the install command"}},
				Action: declarative(func(ctx *cli.Context) error {
					return sys.sync(ctx.Context, syncOptions{config: ctx.String("config"), adopt: ctx.StringSlice("adopt")})
				}),
			},
		},
		Flags: []cli.Flag{
			&cli.StringSliceFlag{
				Name:        "app-env",
				Usage:       "Application env variables",
				Destination: &appEnv,
			},
			&cli.StringFlag{
				Name:        "app-env-file",
				Usage:       "Application env variables file",
				Destination: &appEnvFile,
			},
			&cli.StringFlag{
				Name:        "host",
				Usage:       "Hostname",
				Required:    false,
				Destination: &host,
			},
			&cli.StringSliceFlag{
				Name:        "server-name",
				Usage:       "Nginx server name (repeatable; defaults to --host; explicit names preserve the host in HTTPS redirects)",
				Destination: &serverNames,
				KeepSpace:   true,
				Action: func(ctx *cli.Context, values []string) error {
					return validateServerNames(ctx.String("host"), values)
				},
			},
			&cli.StringFlag{
				Name:        "name",
				Usage:       "Name",
				Required:    false,
				Destination: &name,
			},
			&cli.StringFlag{
				Name:        "upstream-host",
				Usage:       "upstream host (default: 127.0.0.1)",
				Required:    false,
				Destination: &upstreamHost,
			},
			&cli.IntFlag{
				Name:        "port",
				Usage:       "upstream port",
				Required:    false,
				Destination: &upstreamPort,
			},
			&cli.StringFlag{
				Name:        "asset-name",
				Usage:       "Name of the asset (filename prefix)",
				Required:    false,
				Destination: &assetName,
			},
			&cli.BoolFlag{
				Name:        "ws",
				Usage:       "Enable WebSocket support in Nginx",
				Required:    false,
				Destination: &ws,
			},
			&cli.StringFlag{
				Name:        "tmp-dir",
				Usage:       "Temporary directory for installation",
				Required:    false,
				Destination: &tmpDirBase,
			},
		},
		Action: func(ctx *cli.Context) error {
			c, svc, err := parseArgs(ctx.Args())
			if err != nil {
				return err
			}
			serviceName := name
			if serviceName == "" {
				serviceName = host
			}
			if serviceName == "" {
				return errors.New("both host and name are empty")
			}
			if c == Uninstall {
				return sys.uninstall(ctx.Context, serviceName, host)
			}

			if upstreamPort == 0 {
				return fmt.Errorf("invalid upstream port: %d", upstreamPort)
			}
			if upstreamHost == "" {
				upstreamHost = defaultUpstream
			}
			env := appEnv.Value()
			if appEnvFile != "" {
				lines, err := readEnvFile(appEnvFile)
				if err != nil {
					return err
				}
				env = append(env, lines...)
			}
			for i := range env {
				env[i] = unquoteEnv(env[i])
			}
			return sys.install(ctx.Context, installOptions{
				service: svc, env: env, name: serviceName, host: host, serverNames: serverNames.Value(),
				upstreamHost: upstreamHost, upstreamPort: upstreamPort, assetName: assetName, ws: ws, tmpDir: tmpDirBase,
			})
		},
	}

	return app
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := newApp().RunContext(ctx, os.Args); err != nil {
		stop()
		log.Fatal(err)
	}
}
