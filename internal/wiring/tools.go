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
	Config *config.Config

	ShellPolicy *builtin.ShellPolicy
	LSPManager  *lsp.Manager

	WorkspaceRoot string

	// ACP fs/read_text_file cannot preserve binary image bytes.
	DisableViewImage bool
}

func RegisterDefaultTools(ag *agent.Agent, cfg ToolSetConfig) error {
	builtins := []tools.Tool{
		&builtin.ReadFileTool{},
		&builtin.WriteFileTool{},
		&builtin.EditTool{},
	}
	if !cfg.DisableViewImage {
		builtins = append(builtins, &builtin.ViewImageTool{})
	}
	for _, tool := range builtins {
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

	ag.RegisterTool(shellTool)

	ag.RegisterTool(&builtin.GrepTool{})
	ag.RegisterTool(&builtin.GlobTool{})
	if cfg.LSPManager != nil {
		ag.RegisterTool(builtin.NewLSPTool(cfg.LSPManager))
	}

	web, err := WebTools(cfg.Config)
	if err != nil {
		return err
	}
	for _, tool := range web {
		ag.RegisterTool(tool)
	}

	if cfg.WorkspaceRoot != "" {
		ag.AddSafeDirs(subagent.ReportDirectory(cfg.WorkspaceRoot))
	}
	return nil
}

// WebTools keeps the native exploration and general-purpose catalogs in sync.
func WebTools(app *config.Config) ([]tools.Tool, error) {
	var builtins []tools.Tool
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
			builtins = append(builtins, webSearchTool)
		}
		webFetchTool := builtin.NewWebFetchTool(webClient)
		builtins = append(builtins, webFetchTool)
	}

	return builtins, nil
}
