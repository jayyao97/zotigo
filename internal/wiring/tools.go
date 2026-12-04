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

	if cfg.Config != nil {
		webClient := builtin.NewWebClient(builtin.WebConfig{
			SearchProvider: cfg.Config.Tools.Web.SearchProvider,
			DeepSeekAPIKey: cfg.Config.Tools.Web.DeepSeekAPIKey,
			TavilyAPIKey:   cfg.Config.Tools.Web.TavilyAPIKey,
			UserAgent:      cfg.Config.Tools.Web.UserAgent,
			Timeout:        time.Duration(cfg.Config.Tools.Web.TimeoutSec) * time.Second,
			MaxPageSize:    cfg.Config.Tools.Web.MaxPageSize,
		})
		sp, err := builtin.NewSearchProvider(webClient)
		if err != nil {
			return err
		}
		if sp != nil {
			webSearchTool := builtin.NewWebSearchTool(sp)
			childTools = append(childTools, webSearchTool)
			ag.RegisterTool(webSearchTool)
		}
		webFetchTool := builtin.NewWebFetchTool(webClient)
		childTools = append(childTools, webFetchTool)
		ag.RegisterTool(webFetchTool)
	}

	if cfg.Spawn {
		spawnOpts := []subagent.SpawnOption{
			subagent.WithApprovalPolicySource(func() agent.ApprovalPolicy {
				return ag.Describe().ApprovalPolicy
			}),
		}
		if cfg.WorkspaceRoot != "" {
			reportDir := subagent.ReportDirectory(cfg.WorkspaceRoot)
			ag.AddSafeDirs(reportDir)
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
