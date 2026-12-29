package codexworker

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/gorilla/websocket"
	zotigosession "github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/internal/codexapp"
	"github.com/jayyao97/zotigo/internal/hooks"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

type Config struct {
	workerbase.Config
	SocketPath            string
	WorkingDirectory      string
	WorkspaceID           string
	Model                 string
	ReasoningEffort       string
	ApprovalPolicy        string
	ThreadID              string
	SessionStoreRoot      string
	HookDispatcher        workerbase.HookDispatcher
	DeveloperInstructions string
	AutoReview            bool
	AutoReviewPolicy      string
	ChannelManaged        bool
	ChannelToolsVersion   uint64
	SessionToolsVersion   uint64
}

type codexWorkerChannels struct {
	commands     <-chan wire.Command
	inputs       <-chan wire.InputRequest
	approvals    <-chan wire.ApprovalDecision
	interactions <-chan wire.InteractionResponse
	boundResults <-chan wire.ConversationBoundResult
	interrupts   <-chan wire.InterruptTurn
	runtimeTools <-chan wire.RuntimeToolResult
	errors       <-chan error
}

func Run(ctx context.Context, cfg Config) (returnErr error) {
	if cfg.SocketPath == "" || cfg.WorkingDirectory == "" {
		return fmt.Errorf("codex worker requires socket and working directory")
	}
	store, err := zotigosession.NewFileStore(cfg.SessionStoreRoot)
	if err != nil {
		return fmt.Errorf("open session store: %w", err)
	}
	unlock, err := workerbase.AcquireSessionLock(ctx, store, cfg.SessionID)
	if err != nil {
		_ = store.Close()
		return err
	}
	storedSession, err := store.Get(ctx, cfg.SessionID)
	if err != nil {
		_ = unlock()
		_ = store.Close()
		return fmt.Errorf("load Codex session prompt: %w", err)
	}
	if storedSession == nil {
		_ = unlock()
		_ = store.Close()
		return workerbase.ErrSessionNotFound
	}
	cfg.DeveloperInstructions = codexDeveloperInstructions(storedSession.PromptConfig)
	cfg.AutoReview = storedSession.PromptConfig.ReviewAllTools
	cfg.AutoReviewPolicy = codexAutoReviewPolicy(storedSession.PromptConfig)
	cfg.ChannelManaged = storedSession.Capabilities.ChannelRestricted()
	cfg.ChannelToolsVersion = storedSession.Capabilities.ChannelToolsVersion
	cfg.SessionToolsVersion = storedSession.Capabilities.SessionToolsVersion
	var workerConn *websocket.Conn
	var generation string
	var writer *workerbase.Writer
	var appClient *codexapp.Client
	var runtime *Runtime
	runErr := error(nil)
	httpClient := workerbase.NewHTTPClient(cfg.AuthToken)
	defer func() {
		if runtime != nil {
			returnErr = errors.Join(returnErr, runtime.Close())
			returnErr = errors.Join(returnErr, runtime.cleanupSkillFiles())
		}
		if appClient != nil {
			_ = appClient.Close()
		}
		// Finish reporting takes the daemon's session operation lock. Release
		// storage first so workspace archival can wait for shutdown under that lock.
		if unlockErr := unlock(); unlockErr != nil {
			returnErr = errors.Join(returnErr, unlockErr)
		}
		if runErr == nil {
			runErr = returnErr
		}
		// Preserve structured startup failures before closing the worker socket.
		// Otherwise the daemon can observe the disconnect first and replace the
		// useful error with "worker disconnected before becoming ready".
		if runErr != nil && !workerbase.IsExpectedClose(runErr) {
			finishCtx, cancel := context.WithTimeout(context.Background(), workerbase.HTTPTimeout)
			_ = workerbase.ReportFinish(finishCtx, httpClient, strings.TrimRight(cfg.DaemonURL, "/"), cfg.SessionID, generation, runErr)
			cancel()
		}
		if writer != nil {
			writer.Close()
		}
		if workerConn != nil {
			_ = workerConn.Close()
		}
		_ = store.Close()
	}()

	daemonURL := strings.TrimRight(cfg.DaemonURL, "/")
	wsURL, err := workerbase.ConnectURL(daemonURL, cfg.SessionID, cfg.Activation)
	if err != nil {
		return err
	}
	headers := http.Header{}
	if cfg.AuthToken != "" {
		headers.Set("Authorization", "Bearer "+cfg.AuthToken)
	}
	var response *http.Response
	workerConn, response, err = websocket.DefaultDialer.DialContext(ctx, wsURL, headers)
	if err != nil {
		return fmt.Errorf("connect codex worker websocket: %w", workerbase.WebSocketDialError(err, response))
	}
	if response != nil {
		generation = strings.TrimSpace(response.Header.Get(wire.GenerationHeader))
	}
	if generation == "" {
		return fmt.Errorf("connect codex worker websocket: missing worker generation")
	}
	cfg.WorkspaceID = response.Header.Get(wire.WorkspaceHeader)
	writer = workerbase.NewWriter(workerConn, workerbase.DefaultPingInterval, workerbase.DefaultPongWait)
	channels := readCodexWorkerMessages(workerConn)

	appClient, err = codexapp.Dial(ctx, cfg.SocketPath)
	if err != nil {
		return err
	}
	if err = initializeWorkerClient(ctx, appClient); err != nil {
		return err
	}
	if cfg.ThreadID != "" {
		if err := resumeCodexThread(ctx, appClient, cfg); err != nil {
			return err
		}
	}
	if err := workerbase.ReportReady(ctx, httpClient, daemonURL, cfg.SessionID, generation); err != nil {
		return fmt.Errorf("report codex worker ready: %w", err)
	}
	hookDispatcher := cfg.HookDispatcher
	var ownedHookDispatcher *hooks.Dispatcher
	if hookDispatcher == nil {
		hookLogger := log.New(log.Writer(), "[zotigo-hooks] ", log.LstdFlags)
		ownedHookDispatcher, err = hooks.LoadDefault(hookLogger)
		if err != nil {
			hookLogger.Printf("hook_config outcome=failed error=%q", err)
		} else {
			hookDispatcher = ownedHookDispatcher
		}
	}
	if ownedHookDispatcher != nil {
		defer workerbase.CloseHookDispatcher(ownedHookDispatcher)
	}

	runtime = &Runtime{cfg: cfg, store: store, writer: writer, app: appClient, threadID: cfg.ThreadID, messages: make(map[string]string), interactions: make(map[string]codexPendingInteraction), approvals: make(map[string]codexPendingApproval), hooks: hookDispatcher, runtimeToolResults: channels.runtimeTools}
	runtime.toolNames = make(map[string]string)
	runtime.toolArguments = make(map[string]string)
	runtime.toolNativeNames = make(map[string]string)
	go serveCodexWorkerInterrupts(ctx, appClient, channels.interrupts)
	if cfg.ThreadID != "" {
		items, _, err := store.ListDisplayItems(ctx, cfg.SessionID)
		if err != nil {
			return fmt.Errorf("restore Codex display turn: %w", err)
		}
		runtime.restoreOpenTurn(items)
		if cfg.SessionID == workerbase.MainSessionID || storedSession.RuntimeHandoff != "" {
			runtime.restoreMainContext(items)
		}
	}
	cursor, err := workerbase.RecoverCommandCursor(ctx, store, cfg.SessionID)
	if err != nil {
		return err
	}
	runtime.commandSequence = cursor.Sequence
	pendingCommands, err := loadCodexPendingCommands(ctx, httpClient, daemonURL, cfg.SessionID, cursor.Sequence)
	if err != nil {
		return err
	}
	bgPoll := time.NewTicker(3 * time.Second)
	defer bgPoll.Stop()
	for {
		if len(pendingCommands) > 0 && runtime.canApplyCommand(pendingCommands[0]) {
			if err := runtime.applyQueuedCommand(ctx, pendingCommands, channels.boundResults); err != nil {
				runErr = err
				return err
			}
			pendingCommands = pendingCommands[1:]
			continue
		}
		runtime.messagePending = hasQueuedMessage(pendingCommands)
		select {
		case <-bgPoll.C:
			if runtime.needsBackgroundSync() {
				if err := runtime.syncBackground(ctx); err != nil {
					runErr = err
					return runErr
				}
			}
		case err := <-channels.errors:
			runErr = err
			if workerbase.IsExpectedClose(err) {
				return nil
			}
			return err
		case command, ok := <-channels.commands:
			if !ok {
				runErr = errors.New("codex worker command channel closed")
				return runErr
			}
			pendingCommands = enqueueCodexCommand(pendingCommands, runtime.commandSequence, command)
		case request, ok := <-channels.inputs:
			if !ok {
				runErr = errors.New("codex worker input channel closed")
				return runErr
			}
			result := runtime.AcceptInput(ctx, request, channels.boundResults, appClient.Notifications(), channels)
			if !writer.SendInputResult(ctx, result) {
				runErr = fmt.Errorf("send input result: worker websocket closed")
				return runErr
			}
		case response, ok := <-channels.interactions:
			if !ok {
				runErr = errors.New("codex worker interaction channel closed")
				return runErr
			}
			result, fatalErr := runtime.resolveInteraction(response)
			if !writer.SendInteractionResult(ctx, result) {
				runErr = errors.New("send interaction result: worker websocket closed")
				return runErr
			}
			if fatalErr != nil {
				runErr = fatalErr
				return fatalErr
			}
		case decision, ok := <-channels.approvals:
			if !ok {
				runErr = errors.New("codex worker approval channel closed")
				return runErr
			}
			result, fatalErr := runtime.resolveCodexApproval(decision)
			if !writer.SendApprovalResult(ctx, result) {
				runErr = errors.New("send approval result: worker websocket closed")
				return runErr
			}
			if fatalErr != nil {
				runErr = fatalErr
				return fatalErr
			}
		case message, ok := <-appClient.Notifications():
			if !ok {
				runErr = errors.New("codex app-server connection closed")
				return runErr
			}
			if len(message.ID) > 0 && message.Method != "" {
				if err := runtime.handleServerRequest(ctx, message); err != nil {
					var fatal *codexRequestFatalError
					if errors.As(err, &fatal) {
						respondCodexRequestError(appClient, message, -32603, err.Error())
						runErr = fatal
						return fatal
					}
					respondCodexRequestError(appClient, message, -32601, err.Error())
				}
				continue
			}
			if err := runtime.HandleNotification(ctx, message); err != nil {
				runErr = err
				return err
			}
		}
	}
}

func loadCodexPendingCommands(ctx context.Context, client *http.Client, daemonURL, sessionID string, appliedSequence uint64) ([]wire.Command, error) {
	pending := make([]wire.Command, 0)
	cursor := workerbase.CommandCursor{}
	for {
		previousOffset := cursor.Offset
		commands, err := workerbase.FetchCommands(ctx, client, daemonURL, sessionID, cursor)
		if err != nil {
			return nil, fmt.Errorf("load Codex worker commands: %w", err)
		}
		for _, command := range commands.Commands {
			pending = enqueueCodexCommand(pending, appliedSequence, command)
		}
		cursor.Offset = commands.NextOffset
		if commands.NextOffset == previousOffset || len(commands.Commands) < wire.MaxCommandsLimit {
			return pending, nil
		}
	}
}

func enqueueCodexCommand(pending []wire.Command, appliedSequence uint64, command wire.Command) []wire.Command {
	if command.Sequence > 0 && command.Sequence <= appliedSequence {
		return pending
	}
	for _, queued := range pending {
		if (command.Sequence > 0 && queued.Sequence == command.Sequence) || (command.ID != "" && queued.ID == command.ID) {
			return pending
		}
	}
	return append(pending, command)
}

func resumeCodexThread(ctx context.Context, app codexapp.RPC, cfg Config) error {
	params := codexThreadParams(cfg, false)
	params["threadId"] = cfg.ThreadID
	// The previous worker may have released its lease just as app-server
	// starts closing this thread. Retry only that explicit rejection, before
	// reporting ready or reading any commands. Total backoff is 750 ms.
	for delay := 50 * time.Millisecond; ; delay *= 2 {
		if err := ctx.Err(); err != nil {
			return err
		}
		var resumed any
		err := app.Call(ctx, "thread/resume", params, &resumed)
		if err == nil {
			return nil
		}
		var rpcErr *codexapp.RPCError
		if !errors.As(err, &rpcErr) || rpcErr.Code != -32600 {
			return fmt.Errorf("resume codex thread: %w", err)
		}
		msg := strings.ToLower(rpcErr.Message)
		if strings.Contains(msg, "active writer") {
			return fmt.Errorf("%w: %s", workerbase.ErrRuntimeOccupied, rpcErr.Message)
		}
		if !strings.Contains(msg, "is closing") || !strings.Contains(msg, "retry thread/resume") {
			return fmt.Errorf("resume codex thread: %w", err)
		}
		if delay > 400*time.Millisecond {
			return fmt.Errorf("%w: %w", workerbase.ErrRuntimeClosing, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

func readCodexWorkerMessages(conn *websocket.Conn) codexWorkerChannels {
	commands := make(chan wire.Command, workerbase.CommandBufferSize)
	inputs := make(chan wire.InputRequest, workerbase.CommandBufferSize)
	approvals := make(chan wire.ApprovalDecision, workerbase.CommandBufferSize)
	interactions := make(chan wire.InteractionResponse, workerbase.CommandBufferSize)
	boundResults := make(chan wire.ConversationBoundResult, 1)
	interrupts := make(chan wire.InterruptTurn, 1)
	runtimeTools := make(chan wire.RuntimeToolResult, workerbase.CommandBufferSize)
	errorsCh := make(chan error, 1)
	go func() {
		defer close(commands)
		defer close(inputs)
		defer close(approvals)
		defer close(interactions)
		defer close(boundResults)
		defer close(interrupts)
		defer close(runtimeTools)
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				errorsCh <- err
				return
			}
			var message wire.Message
			if err := sonic.Unmarshal(data, &message); err != nil {
				errorsCh <- err
				return
			}
			switch message.Type {
			case wire.MessageCommand:
				if message.Command != nil {
					commands <- *message.Command
				}
			case wire.MessageInputRequest:
				if message.InputRequest != nil {
					inputs <- *message.InputRequest
				}
			case wire.MessageApprovalDecision:
				if message.ApprovalDecision != nil {
					approvals <- *message.ApprovalDecision
				}
			case wire.MessageInteractionResponse:
				if message.InteractionResponse != nil {
					interactions <- *message.InteractionResponse
				}
			case wire.MessageConversationBoundResult:
				if message.ConversationBoundResult != nil {
					boundResults <- *message.ConversationBoundResult
				}
			case wire.MessageInterruptTurn:
				if message.InterruptTurn != nil {
					select {
					case interrupts <- *message.InterruptTurn:
					default:
						errorsCh <- fmt.Errorf("codex worker interrupt buffer full")
						return
					}
				}
			case wire.MessageRuntimeToolResult:
				if message.RuntimeToolResult != nil {
					runtimeTools <- *message.RuntimeToolResult
				}
			}
		}
	}()
	return codexWorkerChannels{commands: commands, inputs: inputs, approvals: approvals, interactions: interactions, boundResults: boundResults, interrupts: interrupts, runtimeTools: runtimeTools, errors: errorsCh}
}

func serveCodexWorkerInterrupts(ctx context.Context, app codexapp.RPC, interrupts <-chan wire.InterruptTurn) {
	for {
		select {
		case <-ctx.Done():
			return
		case interrupt, ok := <-interrupts:
			if !ok {
				return
			}
			interruptCtx, cancel := context.WithTimeout(ctx, workerbase.HTTPTimeout)
			var response any
			_ = app.Call(interruptCtx, "turn/interrupt", map[string]any{
				"threadId": interrupt.ThreadID,
				"turnId":   interrupt.TurnID,
			}, &response)
			cancel()
		}
	}
}

func initializeWorkerClient(ctx context.Context, appClient *codexapp.Client) error {
	var initialized any
	if err := appClient.Call(ctx, "initialize", map[string]any{
		"clientInfo":   map[string]any{"name": "zotigod", "title": "Zotigo", "version": "1"},
		"capabilities": map[string]any{"experimentalApi": true},
	}, &initialized); err != nil {
		return fmt.Errorf("initialize codex worker connection: %w", err)
	}
	if err := appClient.Notify("initialized", map[string]any{}); err != nil {
		return err
	}
	return nil
}
