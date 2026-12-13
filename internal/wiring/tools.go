package wiring

import (
	"time"

	"github.com/jayyao97/zotigo/core/agent"
	"github.com/jayyao97/zotigo/core/config"
	"github.com/jayyao97/zotigo/core/lsp"
	"github.com/jayyao97/zotigo/core/subagent"
	"github.com/jayyao97/zotigo/core/tools"
	"github.com/jayyao97/zotigo/core/tools/builtin"
)

type ToolSetConfig struct {
	Config  *config.Config
	Profile config.ProfileConfig

	ShellPolicy            *builtin.ShellPolicy
	LSPManager             *lsp.Manager
	Spawn                  bool
	WorkspaceRoot          string
	SpawnApprovalRequester subagent.SpawnApprovalRequester
	// ACP fs/read_text_file cannot preserve binary image bytes.
	DisableViewImage bool
}

func RegisterDefaultTools(ag *agent.Agent, cfg ToolSetConfig) error {
	childTools := []tools.Tool{
		&builtin.ReadFileTool{},
		&builtin.WriteFileTool{},
		&builtin.EditTool{},
	}
	if !cfg.DisableViewImage {
		childTools = append(childTools, &builtin.ViewImageTool{})
	}
	for _, tool := range childTools {
		ag.RegisterTool(tool)
	}

	shellOpts := []builtin.ShellOption{}
	if cfg.ShellPolicy != nil {
		shellOpts = append(shellOpts, builtin.WithPolicy(cfg.ShellPolicy))
	}
	shellTool, err := builtin.NewShellTool(shellOpts...)
	if err != nil {
		return err
	}
	childTools = append(childTools, shellTool)
	ag.RegisterTool(shellTool)

	grepTool := &builtin.GrepTool{}
	globTool := &builtin.GlobTool{}
	childTools = append(childTools, grepTool, globTool)
	ag.RegisterTool(grepTool)
	ag.RegisterTool(globTool)

	if cfg.LSPManager != nil {
		lspTool := builtin.NewLSPTool(cfg.LSPManager)
		childTools = append(childTools, lspTool)
		ag.RegisterTool(lspTool)
	}

	web, err := WebTools(cfg.Config)
	if err != nil {
		return err
	}
	for _, tool := range web {
		ag.RegisterTool(tool)
	}
	childTools = append(childTools, web...)

	if cfg.WorkspaceRoot != "" {
		ag.AddSafeDirs(subagent.ReportDirectory(cfg.WorkspaceRoot))
	}
	if cfg.Spawn {
		spawnOpts := []subagent.SpawnOption{
			subagent.WithApprovalPolicySource(func() agent.ApprovalPolicy {
				return ag.Describe().ApprovalPolicy
			}),
		}
		if cfg.WorkspaceRoot != "" {
			reportDir := subagent.ReportDirectory(cfg.WorkspaceRoot)
			spawnOpts = append(spawnOpts, subagent.WithReportDirectory(reportDir))
		}
		if cfg.SpawnApprovalRequester != nil {
			spawnOpts = append(spawnOpts, subagent.WithSpawnApprovalRequester(cfg.SpawnApprovalRequester))
		}
		if cfg.Config != nil {
			fallbackCfg := cfg.Config
			spawnOpts = append(spawnOpts, subagent.WithProfileResolver(func(workDir, name string) (config.ProfileConfig, error) {
				if workDir != "" {
					if liveCfg, err := config.NewManager().LoadForDir(workDir); err == nil {
						_, resolved, resolveErr := liveCfg.ResolveProfile(name)
						return resolved, resolveErr
					}
				}
				_, resolved, err := fallbackCfg.ResolveProfile(name)
				return resolved, err
			}))
		}
		ag.RegisterTool(subagent.NewSpawnTool(cfg.Profile, childTools, spawnOpts...))
	}

	return nil
}

// WebTools keeps the native exploration and general-purpose catalogs in sync.
func WebTools(app *config.Config) ([]tools.Tool, error) {
	var childTools []tools.Tool
	if app != nil {
		webClient := builtin.NewWebClient(builtin.WebConfig{
			SearchProvider: app.Tools.Web.SearchProvider,
			DeepSeekAPIKey: app.Tools.Web.DeepSeekAPIKey,
			TavilyAPIKey:   app.Tools.Web.TavilyAPIKey,
			UserAgent:      app.Tools.Web.UserAgent,
			Timeout:        time.Duration(app.Tools.Web.TimeoutSec) * time.Second,
			MaxPageSize:    app.Tools.Web.MaxPageSize,
		})
		sp, err := builtin.NewSearchProvider(webClient)
		if err != nil {
			return nil, err
		}
		if sp != nil {
			webSearchTool := builtin.NewWebSearchTool(sp)
			childTools = append(childTools, webSearchTool)
		}
		webFetchTool := builtin.NewWebFetchTool(webClient)
		childTools = append(childTools, webFetchTool)
	}

	return childTools, nil
}
