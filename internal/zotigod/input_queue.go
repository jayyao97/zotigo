package zotigod

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	zotigosession "github.com/jayyao97/zotigo/core/session"
	"github.com/jayyao97/zotigo/core/workspace"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
	"github.com/jayyao97/zotigo/internal/zotigod/workerbase"
)

type queuedInputResponse struct {
	publicCommandResponse
	State                 string `json:"state"`
	Revision              int64  `json:"revision"`
	Editable              bool   `json:"editable"`
	Cancellable           bool   `json:"cancellable"`
	ImageEditingSupported bool   `json:"image_editing_supported"`
}

func (h *handler) handleInputQueue(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method == http.MethodPost && h.mainDisabled(id) {
		writeAPIError(w, 409, "Main Agent is disabled")
		return
	}
	if h.catalog == nil {
		writeAPIError(w, 503, "queue storage unavailable")
		return
	}
	if r.Method == http.MethodPost {
		_, found, err := h.catalogRuntime(r.Context(), id)
		if err != nil {
			writeAPIError(w, 500, "read session")
			return
		}
		if !found {
			writeAPIError(w, 404, "session not found")
			return
		}
		var req submitMessageRequest
		if err := readRequiredLimitedJSON(r, &req, maxMessageRequestBytes); err != nil {
			writeAPIError(w, 400, err.Error())
			return
		}
		if strings.HasPrefix(strings.TrimSpace(req.ClientMessageID), "session_tool:") {
			writeAPIError(w, 400, "client_message_id prefix session_tool: is reserved for delegated messages")
			return
		}
		if strings.HasPrefix(strings.TrimSpace(req.ClientMessageID), "trigger:") {
			writeAPIError(w, 400, "client_message_id prefix trigger: is reserved for trigger notifications")
			return
		}
		images, err := validateMessageImages(req.Images)
		if err != nil {
			writeAPIError(w, 400, err.Error())
			return
		}
		text := strings.TrimSpace(req.Text)
		if req.Path != nil || text == "" && len(images) == 0 {
			writeAPIError(w, 400, "message requires text or images; paths are not accepted")
			return
		}
		if len(req.Skills) > 0 {
			selected, err := h.resolveSessionSkills(r.Context(), id, req.Skills)
			if err != nil {
				writeAPIError(w, 400, err.Error())
				return
			}
			req.Skills = make([]string, len(selected))
			for i, skill := range selected {
				req.Skills[i] = skill.Name
			}
		}
		unlock := h.queueOps.lock(id)
		if id == workerbase.MainSessionID {
			// Fence insertion with settings changes after reading the body. Release
			// both locks before writing any response or dispatching the queue.
			releaseQueue := unlock
			h.main.routingMu.RLock()
			unlock = func() {
				h.main.routingMu.RUnlock()
				releaseQueue()
			}
			if !h.mainEnabled() {
				unlock()
				writeAPIError(w, 409, "Main Agent is disabled")
				return
			}
		}
		if unavailable, err := h.ensureSessionActivatable(r.Context(), id); err != nil || unavailable != "" {
			unlock()
			writeAPIError(w, 409, "session is unavailable")
			return
		}
		if req.ClientMessageID != "" {
			existing, err := h.catalog.QueuedInputByID(r.Context(), id, strings.TrimSpace(req.ClientMessageID))
			if err != nil {
				unlock()
				writeAPIError(w, 500, err.Error())
				return
			}
			if existing != nil {
				var command wire.Command
				err = json.Unmarshal(existing.Payload, &command)
				if err == nil {
					err = h.hydrateQueuedImages(&command)
				}
				incoming := wire.Command{Message: &wire.MessageCommandPayload{Text: text, Skills: req.Skills}}
				for _, image := range images {
					incoming.Message.Images = append(incoming.Message.Images, wire.CommandImageData{MimeType: image.MimeType, SizeBytes: image.SizeBytes, Width: image.Width, Height: image.Height, DataBase64: base64.StdEncoding.EncodeToString(image.Data)})
				}
				unlock()
				if err != nil {
					writeAPIError(w, 500, err.Error())
					return
				}
				if !sessionlog.SameCommandInput(command, incoming) {
					writeAPIError(w, 409, sessionlog.ErrCommandIDConflict.Error())
					return
				}
				result := publicCommandFromCommand(command)
				result.Type = "queued"
				writeAPIJSON(w, 200, result)
				return
			}
		}
		rows, err := h.catalog.QueuedInputs(r.Context(), id)
		if err != nil {
			unlock()
			writeAPIError(w, 500, err.Error())
			return
		}
		if err := validateQueueCapacity(rows, text, images); err != nil {
			unlock()
			writeAPIError(w, 400, err.Error())
			return
		}
		command, storedImages, refs, err := h.prepareSessionInputCommand(r.Context(), id, strings.TrimSpace(req.ClientMessageID), text, images, req.Skills, false)
		if err == nil {
			// The queue retains file references, never another copy of image base64.
			for i := range command.Message.Images {
				command.Message.Images[i].DataBase64 = ""
			}
			var data []byte
			data, err = json.Marshal(command)
			if err == nil {
				err = h.catalog.QueueInput(r.Context(), id, command.ID, data)
			}
		}
		if err != nil {
			_ = h.deleteMessageImageRefs(context.Background(), id, sessionlog.ImageRefNames(refs))
			sessionlog.CleanupMessageImageBlobs(storedImages)
		}
		unlock()
		if err != nil {
			writeAPIError(w, 500, err.Error())
			return
		}
		result := publicCommandFromCommand(command)
		result.Type = "queued"
		writeAPIJSON(w, http.StatusCreated, result)
		go func() { _ = h.dispatchQueuedInputs(id, false, false) }()
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET, POST")
		writeAPIError(w, 405, "method not allowed")
		return
	}
	rows, err := h.catalog.QueuedInputs(r.Context(), id)
	if err != nil {
		writeAPIError(w, 500, err.Error())
		return
	}
	result := make([]queuedInputResponse, 0, len(rows))
	for _, row := range rows {
		var command wire.Command
		if err := json.Unmarshal(row.Payload, &command); err != nil {
			writeAPIError(w, 500, "invalid queued input")
			return
		}
		cancellable := row.BatchID == "" && row.State != "sending"
		result = append(result, queuedInputResponse{publicCommandResponse: publicCommandFromCommand(command), State: row.State, Revision: row.Revision, Editable: cancellable && !row.Delegated, Cancellable: cancellable, ImageEditingSupported: true})
	}
	writeAPIJSON(w, 200, map[string]any{"items": result})
}

func (h *handler) handleQueuedInput(w http.ResponseWriter, r *http.Request) {
	id, itemID := r.PathValue("id"), r.PathValue("item")
	if h.catalog == nil {
		writeAPIError(w, 503, "queue storage unavailable")
		return
	}
	if r.Method != http.MethodPatch && r.Method != http.MethodDelete {
		w.Header().Set("Allow", "PATCH, DELETE")
		writeAPIError(w, 405, "method not allowed")
		return
	}
	var req struct {
		Text         string `json:"text"`
		Revision     int64  `json:"revision"`
		ImageIndices *[]int `json:"image_indices"`
	}
	if err := readRequiredLimitedJSON(r, &req, maxMessageRequestBytes); err != nil {
		writeAPIError(w, 400, err.Error())
		return
	}
	unlock := h.queueOps.lock(id)
	defer unlock()
	rows, err := h.catalog.QueuedInputs(r.Context(), id)
	if err != nil {
		writeAPIError(w, 500, err.Error())
		return
	}
	for _, row := range rows {
		if row.ID != itemID {
			continue
		}
		var command wire.Command
		if err := json.Unmarshal(row.Payload, &command); err != nil || command.Message == nil {
			writeAPIError(w, 500, "invalid queued input")
			return
		}
		command.Message.Text = strings.TrimSpace(req.Text)
		if r.Method == http.MethodPatch && row.Delegated {
			writeAPIError(w, 409, "delegated messages have fixed content")
			return
		}
		if r.Method == http.MethodPatch && strings.HasPrefix(row.ID, "trigger:") {
			writeAPIError(w, 409, "trigger notifications have fixed content; cancel and send a new message instead")
			return
		}
		if r.Method == http.MethodPatch && req.ImageIndices != nil {
			images := make([]wire.CommandImageData, 0, len(*req.ImageIndices))
			seen := make(map[int]bool)
			for _, index := range *req.ImageIndices {
				if index < 0 || index >= len(command.Message.Images) || seen[index] {
					writeAPIError(w, 400, "invalid image_indices")
					return
				}
				seen[index] = true
				images = append(images, command.Message.Images[index])
			}
			command.Message.Images = images
		}
		if r.Method == http.MethodPatch && command.Message.Text == "" && len(command.Message.Images) == 0 {
			writeAPIError(w, 400, "message requires text or images")
			return
		}
		if r.Method == http.MethodPatch {
			other := make([]workspace.QueuedInput, 0, len(rows))
			for _, candidate := range rows {
				if candidate.ID != itemID {
					other = append(other, candidate)
				}
			}
			images := make([]sessionlog.MessageImage, 0, len(command.Message.Images))
			for _, image := range command.Message.Images {
				images = append(images, sessionlog.MessageImage{SizeBytes: image.SizeBytes})
			}
			if err := validateQueueCapacity(other, command.Message.Text, images); err != nil {
				writeAPIError(w, 400, err.Error())
				return
			}
		}
		data, err := json.Marshal(command)
		if err == nil {
			err = h.catalog.UpdateQueuedInput(r.Context(), id, itemID, req.Revision, data, r.Method == http.MethodDelete)
		}
		if errors.Is(err, workspace.ErrQueueConflict) {
			writeAPIError(w, 409, err.Error())
			return
		}
		if err != nil {
			writeAPIError(w, 500, err.Error())
			return
		}
		writeAPIJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	writeAPIError(w, 404, "queued input not found")
}

func (h *handler) handleSendQueuedInput(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeAPIError(w, 405, "method not allowed")
		return
	}
	if h.catalog == nil {
		writeAPIError(w, 503, "queue storage unavailable")
		return
	}
	var req struct {
		Revision int64 `json:"revision"`
	}
	if err := readRequiredLimitedJSON(r, &req, maxMessageRequestBytes); err != nil {
		writeAPIError(w, 400, err.Error())
		return
	}
	id, itemID := r.PathValue("id"), r.PathValue("item")
	unlock := h.queueOps.lock(id)
	defer unlock()
	// Keep admission alive if the caller disconnects; a lost HTTP response must
	// not turn an already accepted input into an editable queue entry.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	row, err := h.catalog.QueuedInputByID(ctx, id, itemID)
	if err != nil {
		writeAPIError(w, 500, err.Error())
		return
	}
	if row == nil {
		writeAPIError(w, 404, "queued input not found")
		return
	}
	if row.State == "sent" {
		writeAPIJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	if row.Revision != req.Revision || row.BatchID != "" || (row.State != "queued" && row.State != "paused") {
		writeAPIError(w, 409, workspace.ErrQueueConflict.Error())
		return
	}
	if row.Delegated {
		writeAPIError(w, 409, "delegated messages must wait for the next turn")
		return
	}
	if _, err = h.ensureSessionRunning(ctx, id); err == nil && !h.ensureWorkerOnline(ctx, id) {
		err = errWorkerOffline
	}
	if err == nil {
		row.BatchID = "queue_" + uuid.NewString()
		if strings.HasPrefix(row.ID, "trigger:") {
			row.BatchID = row.ID
		}
		err = h.catalog.ClaimQueuedInput(ctx, id, itemID, req.Revision, row.BatchID)
		if err == nil {
			err = h.submitQueuedInputs(ctx, id, []workspace.QueuedInput{*row}, false)
		}
	}
	if err != nil {
		writeAPIError(w, 409, err.Error())
		return
	}
	writeAPIJSON(w, 200, map[string]bool{"ok": true})
}

func (h *handler) handleResumeInputQueue(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeAPIError(w, 405, "method not allowed")
		return
	}
	if err := h.dispatchQueuedInputs(id, true, false); err != nil {
		writeAPIError(w, 409, err.Error())
		return
	}
	writeAPIJSON(w, 200, map[string]bool{"ok": true})
}

// Called after idle notification, outside the worker receive loop: admission
// waits for that same loop to deliver the acknowledgement.
func (h *handler) dispatchQueuedInputs(id string, resume, afterTurn bool) (resultErr error) {
	if h.catalog == nil {
		return fmt.Errorf("queue storage unavailable")
	}
	unlock := h.queueOps.lock(id)
	defer unlock()
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, h.catalog.PauseQueuedInputs(context.Background(), id))
			if h.logger != nil {
				h.logger.Printf("dispatch queued input: session=%s error=%v", id, resultErr)
			}
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	queued, err := h.catalog.QueuedInputs(ctx, id)
	if err != nil || len(queued) == 0 {
		return err
	}
	// An acknowledgement may be lost even though the worker durably admitted
	// the batch. Reconcile it before checking whether a turn is still active.
	items, _, err := h.items.LoadItems(ctx, id)
	if err != nil {
		return err
	}
	for _, row := range queued {
		if row.BatchID == "" {
			continue
		}
		for _, item := range items {
			if item.ID == row.BatchID && item.Command != nil && (item.Command.Type == wire.CommandMessage || item.Command.Type == wire.CommandSteering) {
				if err := h.catalog.FinishQueuedBatch(ctx, id, row.BatchID, true); err != nil {
					return err
				}
				break
			}
		}
	}
	turnActive := sessionlog.LastOpenTurnID(items) != ""
	if hasPendingMessageCommand(items) || sessionlog.HasPendingHumanRequest(items) || (turnActive && resume) {
		if resume {
			return sessionlog.ErrActiveTurn
		}
		return nil
	}
	// A delegated message is queued only after a worker reported a busy turn.
	// Any wakeup can win the race with its idle event, including an HTTP enqueue.
	if !resume && !turnActive && (afterTurn || slices.ContainsFunc(queued, func(row workspace.QueuedInput) bool { return row.Delegated && row.BatchID == "" })) {
		for i := len(items) - 1; i >= 0; i-- {
			switch items[i].Type {
			case zotigosession.DisplayItemTurnFailed, zotigosession.DisplayItemTurnInterrupted:
				return h.catalog.PauseQueuedInputs(ctx, id)
			case zotigosession.DisplayItemTurnCompleted:
				i = -1
			}
		}
	}
	if h.workers.InputStopping(id) {
		if resume {
			return errWorkerInputStopping
		}
		return nil
	}
	rows, err := h.catalog.QueuedInputs(ctx, id)
	if err != nil || len(rows) == 0 {
		return err
	}
	if !resume {
		for _, row := range rows {
			if row.State != "queued" {
				return nil
			}
		}
	}
	var steering *workspace.QueuedInput
	if turnActive {
		// Only explicitly opted-in callbacks may pass ordinary queued messages
		// while a turn is active. Paused/uncertain batches above remain a fence.
		for _, row := range rows {
			if !strings.HasPrefix(row.ID, "trigger:") {
				continue
			}
			trigger, err := h.catalog.Trigger(ctx, strings.TrimPrefix(row.ID, "trigger:"))
			if err != nil {
				return err
			}
			if trigger.DeliveryMode == "steer" {
				copy := row
				steering = &copy
				break
			}
		}
		if steering == nil {
			return nil
		}
	}
	releaseWorker := h.workers.holdDispatch(id)
	defer releaseWorker()
	if _, err = h.ensureSessionRunning(ctx, id); err != nil {
		return err
	}
	if !h.ensureWorkerOnline(ctx, id) {
		return errWorkerOffline
	}
	if steering != nil {
		steering.BatchID = steering.ID
		err = h.catalog.ClaimQueuedInput(ctx, id, steering.ID, steering.Revision, steering.BatchID)
		rows = []workspace.QueuedInput{*steering}
	} else {
		rows, err = h.catalog.ClaimQueuedInputs(ctx, id, "queue_"+uuid.NewString(), resume)
	}
	if err != nil || len(rows) == 0 {
		return err
	}
	return h.submitQueuedInputs(ctx, id, rows, true)
}

func (h *handler) submitQueuedInputs(ctx context.Context, id string, rows []workspace.QueuedInput, automatic bool) error {
	if rows[0].Delegated {
		submitted := false
		err := h.withDelegatedInput(ctx, id, rows[0].ID, true, func(op sessionToolOperation) error {
			submitted = true
			return h.submitAuthorizedQueuedInputs(ctx, id, rows, true, &op)
		})
		if err != nil && !submitted {
			return errors.Join(err, h.catalog.ReleaseQueuedBatch(ctx, id, rows[0].BatchID))
		}
		return err
	}
	return h.submitAuthorizedQueuedInputs(ctx, id, rows, automatic, nil)
}

func (h *handler) submitAuthorizedQueuedInputs(ctx context.Context, id string, rows []workspace.QueuedInput, automatic bool, delegated *sessionToolOperation) error {
	h.updateMu.RLock()
	defer h.updateMu.RUnlock()
	command, err := mergeQueuedInputs(rows)
	if h.updater != nil && h.updater.Draining() {
		err = fmt.Errorf("%w: daemon is waiting to apply an update", errSessionUnavailable)
	}
	possiblyAdmitted := false
	var admitted wire.Command
	if err == nil {
		err = h.hydrateQueuedImages(&command)
	}
	if err == nil {
		var submission *workerInputSubmission
		operationUnlock := h.sessionOps.lock(id)
		if h.mainDisabled(id) {
			err = errSessionUnavailable
		} else if unavailable, checkErr := h.ensureSessionActivatable(ctx, id); checkErr != nil {
			err = checkErr
		} else if unavailable != "" {
			err = errSessionUnavailable
		} else {
			request := wire.InputRequest{Command: command, StartOnly: automatic}
			if delegated != nil {
				request.RequiredApprovalPolicy = delegated.targetApproval()
				request.RequiredPromptRevision = delegated.PromptConfig.Revision
				request.RequirePromptRevision = true
				expected := wire.Command{Message: &wire.MessageCommandPayload{Text: delegated.Input.Text, RequestContext: delegated.Origin}}
				if delegated.Name != "send_message" || !sessionlog.SameCommandInput(command, expected) {
					err = sessionlog.ErrCommandIDConflict
				} else {
					err = h.checkInputConstraints(ctx, id, delegated.inputConstraints())
				}
			}
			if strings.HasPrefix(command.ID, "trigger:") {
				var stored *zotigosession.Session
				stored, err = h.validateTriggerInput(ctx, id, command.ID)
				if err == nil {
					var trigger workspace.Trigger
					trigger, err = h.catalog.Trigger(ctx, strings.TrimPrefix(command.ID, "trigger:"))
					manualNotification := !automatic && isQueuedNotification(trigger)
					request.StartOnly = trigger.DeliveryMode != "steer" && !manualNotification
					if err == nil && !request.StartOnly {
						err = sessionlog.ValidateTriggerSteering(ctx, h.items, id, command)
						if !automatic && errors.Is(err, sessionlog.ErrActiveTurn) {
							err = errors.New("resolve the pending approval or question before sending this notification")
						}
					}
					request.RequiredApprovalPolicy = stored.ApprovalPolicy
					request.RequiredPromptRevision = stored.PromptConfig.Revision
					request.RequirePromptRevision = true
				}
			}
			if err == nil {
				if delegated == nil {
					h.attachMainContext(ctx, id, &request)
				}
				submission, err = h.workers.BeginInput(id, request)
			}
			if err == nil {
				submission.OnFinish(h.sessionOps.reserveInput(id))
			}
		}
		operationUnlock()
		if err == nil {
			possiblyAdmitted = true
			admitted, err = submission.Await(ctx)
			var rejected *workerInputError
			if errors.As(err, &rejected) {
				// A worker reply ends this admission attempt. Reconcile generic
				// failures against its synchronous durable admission record.
				// Transport timeouts have no such boundary and remain uncertain.
				switch rejected.Code {
				case "no_active_turn", "active_turn", "turn_mismatch", "input_policy_mismatch":
					possiblyAdmitted = false
				case "input_failed", "command_id_conflict":
					items, _, loadErr := h.items.LoadItems(context.Background(), id)
					if loadErr != nil {
						err = errors.Join(err, loadErr)
						break
					}
					possiblyAdmitted = false
					for _, item := range items {
						if item.ID == rows[0].BatchID && item.Command != nil &&
							(item.Command.Type == wire.CommandMessage || item.Command.Type == wire.CommandSteering) {
							possiblyAdmitted = true
							err = nil
							admitted = wire.Command{ID: item.ID, Type: item.Command.Type}
							break
						}
					}
				}
			}
		}
	}
	if err != nil && !possiblyAdmitted {
		releaseErr := h.catalog.ReleaseQueuedBatch(context.Background(), id, rows[0].BatchID)
		// Automatic dispatch can retry at the next idle boundary. Send now
		// must report a rejected attempt even when the item stays queued.
		if automatic && (errors.Is(err, sessionlog.ErrActiveTurn) || errors.Is(err, errWorkerInputStopping)) && releaseErr == nil {
			return nil
		}
		return errors.Join(err, releaseErr)
	}
	finishErr := h.catalog.FinishQueuedBatch(context.Background(), id, rows[0].BatchID, err == nil)
	if err == nil {
		// The worker decides: a send-now during a turn is admitted as steering.
		h.requestAutoTitleForCommand(id, admitted)
	}
	return errors.Join(err, finishErr)
}

func (h *handler) hydrateQueuedImages(command *wire.Command) error {
	if command.Message == nil {
		return fmt.Errorf("queued input has no message")
	}
	images := make([]zotigosession.DisplayCommandImage, 0, len(command.Message.Images))
	for _, image := range command.Message.Images {
		images = append(images, zotigosession.DisplayCommandImage{MimeType: image.MimeType, SizeBytes: image.SizeBytes, Width: image.Width, Height: image.Height, BlobPath: image.BlobPath})
	}
	var err error
	command.Message.Images, err = sessionlog.CommandImagesFromDisplay(images, h.sessionStoreRoot())
	return err
}

func validateQueueCapacity(rows []workspace.QueuedInput, text string, images []sessionlog.MessageImage) error {
	// Child reports are separately bounded at launch and never merged into
	// a batch of ordinary user messages.
	ordinary := 0
	for _, row := range rows {
		if !isChildReport(row.ID) {
			ordinary++
		}
	}
	if ordinary >= 100 {
		return fmt.Errorf("queue contains too many messages (maximum 100)")
	}
	size, count := len(text), len(images)
	for _, image := range images {
		size += base64.StdEncoding.EncodedLen(image.SizeBytes)
	}
	for _, row := range rows {
		if isChildReport(row.ID) {
			continue
		}
		var command wire.Command
		if err := json.Unmarshal(row.Payload, &command); err != nil {
			return err
		}
		if command.Message == nil {
			return fmt.Errorf("invalid queued input")
		}
		size += len(command.Message.Text)
		count += len(command.Message.Images)
		for _, image := range command.Message.Images {
			size += base64.StdEncoding.EncodedLen(image.SizeBytes)
		}
	}
	if count > sessionlog.MaxMessageImages || size > maxMessageRequestBytes-4096 {
		return fmt.Errorf("combined queued input exceeds the message attachment or size limit")
	}
	return nil
}

func mergeQueuedInputs(rows []workspace.QueuedInput) (wire.Command, error) {
	command := wire.Command{ID: rows[0].BatchID, Type: wire.CommandMessage, CreatedAt: time.Now().UTC(), Message: &wire.MessageCommandPayload{}}
	texts := []string{}
	seen := map[string]bool{}
	for _, row := range rows {
		var input wire.Command
		if err := json.Unmarshal(row.Payload, &input); err != nil {
			return command, err
		}
		if input.Message == nil {
			return command, fmt.Errorf("queued input %s has no message", row.ID)
		}
		if strings.HasPrefix(row.ID, "trigger:") || row.Delegated {
			if len(rows) != 1 || row.BatchID != row.ID {
				return command, fmt.Errorf("host-created input cannot be merged")
			}
			command.Message.RequestContext = input.Message.RequestContext.Clone()
		}
		if input.Message.Text != "" {
			texts = append(texts, input.Message.Text)
		}
		command.Message.Images = append(command.Message.Images, input.Message.Images...)
		for _, name := range input.Message.Skills {
			if !seen[name] {
				command.Message.Skills = append(command.Message.Skills, name)
				seen[name] = true
			}
		}
	}
	command.Message.Text = strings.Join(texts, "\n\n")
	return command, nil
}
