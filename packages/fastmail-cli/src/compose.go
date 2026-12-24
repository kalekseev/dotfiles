package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"strings"
	"unicode"
)

const (
	draftCreationID       = "draft"
	replacementCreationID = "replacement"
	submissionCreationID  = "send"
)

type identity struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

type messageBody struct {
	Plain string
	HTML  string
}

type identityGetResponse struct {
	List []identity `json:"list"`
}

type setError struct {
	Type        string `json:"type"`
	Description string `json:"description"`
}

type createdObject struct {
	ID string `json:"id"`
}

type setResponse struct {
	NewState     string                     `json:"newState"`
	Created      map[string]createdObject   `json:"created"`
	NotCreated   map[string]setError        `json:"notCreated"`
	Updated      map[string]json.RawMessage `json:"updated"`
	NotUpdated   map[string]setError        `json:"notUpdated"`
	Destroyed    []string                   `json:"destroyed"`
	NotDestroyed map[string]setError        `json:"notDestroyed"`
}

type draftResult struct {
	ID          string
	To          []address
	CC          []address
	Attachments []draftAttachment
}

// draftRequest describes a new, non-reply draft.
type draftRequest struct {
	To          []address
	CC          []address
	Subject     string
	Body        messageBody
	Attachments []localAttachment
}

// replyRequest describes a reply draft. To and CC replace the computed
// recipients when they are non-empty.
type replyRequest struct {
	EmailID         string
	SubjectOverride string
	Body            messageBody
	To              []address
	CC              []address
	ReplyAll        bool
	Attachments     []localAttachment
}

type draftChanges struct {
	Subject           *string
	Body              *messageBody
	Recipients        []address
	CC                []address
	Attachments       []localAttachment
	RemoveAttachments []string
}

type draftTarget struct {
	State       string
	Attachments []jmapPart
	Email       map[string]any
}

type draftEditResult struct {
	ID          string
	ReplacedID  string
	Updated     []string
	Attachments []draftAttachment
	Warning     string
}

type sendResult struct {
	EmailID      string
	SubmissionID string
	Recipient    string
	Warning      string
}

type selfDelivery struct {
	Identity identity
	// OwnAddresses holds every identity address of the account, including
	// wildcard identities such as *@example.com.
	OwnAddresses []string
	DraftsID     string
	SentID       string
}

// draftEmail is the content of a draft created by this CLI.
type draftEmail struct {
	To          []address
	CC          []address
	Subject     string
	Body        messageBody
	InReplyTo   []string
	References  []string
	Attachments []draftAttachment
}

func (c *jmapClient) createDraft(ctx context.Context, request draftRequest) (draftResult, error) {
	if len(request.To) == 0 {
		return draftResult{}, fmt.Errorf("a draft requires at least one recipient")
	}
	delivery, err := c.selfDelivery(ctx, false)
	if err != nil {
		return draftResult{}, err
	}
	attachments, err := c.uploadAttachments(ctx, request.Attachments)
	if err != nil {
		return draftResult{}, err
	}
	emailID, err := c.createDraftEmail(ctx, delivery, draftEmail{
		To:          request.To,
		CC:          request.CC,
		Subject:     request.Subject,
		Body:        request.Body,
		Attachments: attachments,
	})
	if err != nil {
		return draftResult{}, err
	}
	return draftResult{ID: emailID, To: request.To, CC: request.CC, Attachments: attachments}, nil
}

func (c *jmapClient) createReplyDraft(ctx context.Context, request replyRequest) (draftResult, error) {
	delivery, err := c.selfDelivery(ctx, false)
	if err != nil {
		return draftResult{}, err
	}
	session, err := c.getSession(ctx)
	if err != nil {
		return draftResult{}, err
	}
	responses, err := c.call(
		ctx,
		methodCall{
			Name: "Email/get",
			ID:   "reply-source",
			Args: map[string]any{
				"accountId": session.PrimaryAccounts[mailCapability],
				"ids":       []string{request.EmailID},
				"properties": []string{
					"id", "from", "to", "cc", "replyTo", "subject", "messageId", "references",
				},
			},
		},
	)
	if err != nil {
		return draftResult{}, fmt.Errorf("read reply source: %w", err)
	}
	var got emailGetResponse
	if err := json.Unmarshal(responses["reply-source"].Args, &got); err != nil {
		return draftResult{}, fmt.Errorf("decode reply source: %w", err)
	}
	if len(got.List) != 1 {
		return draftResult{}, fmt.Errorf("reply source email not found")
	}
	original := got.List[0]
	to, cc := replyRecipients(original, delivery.isOwnAddress, request.ReplyAll)
	if len(request.To) > 0 {
		to = request.To
	}
	if len(request.CC) > 0 {
		cc = request.CC
	}
	cc = withoutAddresses(cc, to)
	if len(to) == 0 {
		return draftResult{}, fmt.Errorf("reply source has no usable recipient; use --to")
	}
	subject := request.SubjectOverride
	if strings.TrimSpace(subject) == "" {
		subject = replySubject(original.Subject)
	}
	references := append([]string{}, original.References...)
	references = appendUnique(references, original.MessageID...)
	attachments, err := c.uploadAttachments(ctx, request.Attachments)
	if err != nil {
		return draftResult{}, err
	}
	emailID, err := c.createDraftEmail(ctx, delivery, draftEmail{
		To:          to,
		CC:          cc,
		Subject:     subject,
		Body:        request.Body,
		InReplyTo:   original.MessageID,
		References:  references,
		Attachments: attachments,
	})
	if err != nil {
		return draftResult{}, err
	}
	return draftResult{ID: emailID, To: to, CC: cc, Attachments: attachments}, nil
}

// replyRecipients picks reply recipients like a normal mail client. A reply to
// a message the account sent goes to the original recipients, not back to the
// account itself.
func replyRecipients(original jmapEmail, isOwn func(string) bool, replyAll bool) (to, cc []address) {
	fromSelf := false
	for _, sender := range original.From {
		if isOwn(sender.Email) {
			fromSelf = true
			break
		}
	}
	if fromSelf {
		to = withoutOwnAddresses(original.To, isOwn)
		if len(to) == 0 {
			// A note to self: keep replying to self.
			to = original.To
		}
		cc = withoutOwnAddresses(original.CC, isOwn)
		return uniqueAddresses(to), withoutAddresses(uniqueAddresses(cc), to)
	}
	to = original.ReplyTo
	if len(to) == 0 {
		to = original.From
	}
	to = uniqueAddresses(to)
	if replyAll {
		others := append(append([]address{}, original.To...), original.CC...)
		cc = withoutAddresses(uniqueAddresses(withoutOwnAddresses(others, isOwn)), to)
	}
	return to, cc
}

func (delivery selfDelivery) isOwnAddress(email string) bool {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return false
	}
	if strings.EqualFold(email, delivery.Identity.Email) {
		return true
	}
	for _, own := range delivery.OwnAddresses {
		own = strings.ToLower(strings.TrimSpace(own))
		if own == email {
			return true
		}
		if domain, ok := strings.CutPrefix(own, "*@"); ok && domain != "" && strings.HasSuffix(email, "@"+domain) {
			return true
		}
	}
	return false
}

func withoutOwnAddresses(addresses []address, isOwn func(string) bool) []address {
	result := make([]address, 0, len(addresses))
	for _, candidate := range addresses {
		if !isOwn(candidate.Email) {
			result = append(result, candidate)
		}
	}
	return result
}

func uniqueAddresses(addresses []address) []address {
	return withoutAddresses(addresses, nil)
}

// withoutAddresses returns addresses without duplicates and without any
// address present in excluded.
func withoutAddresses(addresses, excluded []address) []address {
	seen := make(map[string]bool, len(addresses)+len(excluded))
	for _, candidate := range excluded {
		seen[strings.ToLower(candidate.Email)] = true
	}
	var result []address
	for _, candidate := range addresses {
		key := strings.ToLower(candidate.Email)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		result = append(result, candidate)
	}
	return result
}

func (c *jmapClient) editDraft(ctx context.Context, draftID string, changes draftChanges) (draftEditResult, error) {
	target, err := c.draftTarget(ctx, draftID, true)
	if err != nil {
		return draftEditResult{}, err
	}

	removedIndexes, err := selectRemovedAttachments(target.Attachments, changes.RemoveAttachments)
	if err != nil {
		return draftEditResult{}, err
	}
	kept := make([]draftAttachment, 0, len(target.Attachments))
	removedPartIDs := make(map[string]bool, len(removedIndexes))
	var total int64
	for index, part := range target.Attachments {
		if removedIndexes[index] {
			removedPartIDs[part.PartID] = true
			continue
		}
		kept = append(kept, draftAttachmentFromPart(part))
		total += part.Size
	}
	if len(kept)+len(changes.Attachments) > maxDraftAttachments {
		return draftEditResult{}, fmt.Errorf("a draft accepts at most %d attachments", maxDraftAttachments)
	}
	for _, file := range changes.Attachments {
		total += file.Size
	}
	if len(changes.Attachments) > 0 && total > maxDraftAttachmentBytes {
		return draftEditResult{}, fmt.Errorf(
			"attachments would total %s, which exceeds the %s limit per draft",
			formatBytes(total), formatBytes(maxDraftAttachmentBytes),
		)
	}

	replacement := target.Email
	updated := make([]string, 0, 5)
	if len(changes.Recipients) > 0 {
		replacement["to"] = changes.Recipients
		updated = append(updated, "to")
	}
	if len(changes.CC) > 0 {
		replacement["cc"] = changes.CC
		updated = append(updated, "cc")
	}
	if changes.Subject != nil {
		replacement["subject"] = *changes.Subject
		updated = append(updated, "subject")
	}

	added, err := c.uploadAttachments(ctx, changes.Attachments)
	if err != nil {
		return draftEditResult{}, err
	}
	finalAttachments := append(kept, added...)
	if changes.Body != nil {
		// Rebuild the body and carry over every attachment that is kept.
		setMessageBody(replacement, *changes.Body, finalAttachments)
		updated = append(updated, "body")
	} else {
		structure, _ := replacement["bodyStructure"].(map[string]any)
		if len(removedPartIDs) > 0 && !removeBodyParts(structure, removedPartIDs) {
			structure = nil
		}
		if len(removedPartIDs) > 0 {
			structure = collapseSingleMultipart(structure)
		}
		sanitizeDraftBodyPart(structure, bodyValuesOf(replacement))
		if structure == nil {
			structure = map[string]any{"partId": "text", "type": "text/plain"}
			replacement["bodyValues"] = map[string]any{"text": map[string]any{"value": ""}}
		}
		replacement["bodyStructure"] = withAttachmentParts(structure, added)
	}
	sanitizeBodyValues(replacement)
	if len(removedPartIDs) > 0 || len(added) > 0 {
		updated = append(updated, "attachments")
	}

	responses, err := c.setDraft(ctx, draftID, target.State, "edit-draft", map[string]any{
		"create": map[string]any{replacementCreationID: replacement},
	})
	if err != nil {
		return draftEditResult{}, fmt.Errorf("edit draft: %w", err)
	}
	replacementID, err := createdID(responses["edit-draft"].Args, replacementCreationID)
	if err != nil {
		return draftEditResult{}, fmt.Errorf("edit draft: %w", err)
	}
	result := draftEditResult{
		ID:          replacementID,
		ReplacedID:  draftID,
		Updated:     updated,
		Attachments: finalAttachments,
	}
	newState, err := newSetState(responses["edit-draft"].Args)
	if err != nil {
		result.Warning = fmt.Sprintf("replacement draft %s was created, but original draft %s was retained: %v", replacementID, draftID, err)
		return result, nil
	}
	if err := c.destroyDraftAtState(ctx, draftID, newState); err != nil {
		result.Warning = fmt.Sprintf("replacement draft %s was created, but original draft %s was retained: %v", replacementID, draftID, err)
	}
	return result, nil
}

// collapseSingleMultipart replaces a multipart/mixed root that has only one
// child with that child.
func collapseSingleMultipart(structure map[string]any) map[string]any {
	if structure == nil {
		return nil
	}
	subParts, _ := structure["subParts"].([]any)
	partType, _ := structure["type"].(string)
	if strings.EqualFold(partType, "multipart/mixed") && len(subParts) == 1 {
		if child, ok := subParts[0].(map[string]any); ok {
			return child
		}
	}
	return structure
}

// withAttachmentParts appends attachment parts to a body structure, wrapping
// it in multipart/mixed when it is not one already.
func withAttachmentParts(structure map[string]any, attachments []draftAttachment) map[string]any {
	if len(attachments) == 0 {
		return structure
	}
	partType, _ := structure["type"].(string)
	subParts, isMultipart := structure["subParts"].([]any)
	if !strings.EqualFold(partType, "multipart/mixed") || !isMultipart {
		structure = map[string]any{"type": "multipart/mixed", "subParts": []any{structure}}
		subParts = structure["subParts"].([]any)
	}
	for _, part := range attachments {
		subParts = append(subParts, part.bodyPart())
	}
	structure["subParts"] = subParts
	return structure
}

func (c *jmapClient) deleteDraft(ctx context.Context, draftID string) error {
	target, err := c.draftTarget(ctx, draftID, false)
	if err != nil {
		return err
	}
	return c.destroyDraftAtState(ctx, draftID, target.State)
}

func (c *jmapClient) destroyDraftAtState(ctx context.Context, draftID, state string) error {
	responses, err := c.setDraft(ctx, draftID, state, "delete-draft", map[string]any{
		"destroy": []string{draftID},
	})
	if err != nil {
		return fmt.Errorf("delete draft: %w", err)
	}
	if err := destroyedObject(responses["delete-draft"].Args, draftID); err != nil {
		return fmt.Errorf("delete draft: %w", err)
	}
	return nil
}

// setDraft calls Email/set on the condition that the draft hasn't changed since
// state. The state covers the whole account, so new mail changes it too. After a
// mismatch it reads the draft again and retries if the draft is still there: the
// content of an email never changes in JMAP, an edit replaces the email.
func (c *jmapClient) setDraft(ctx context.Context, draftID, state, callID string, args map[string]any) (map[string]methodResponse, error) {
	session, err := c.getSession(ctx)
	if err != nil {
		return nil, err
	}
	args["accountId"] = session.PrimaryAccounts[mailCapability]
	for attempt := 1; ; attempt++ {
		args["ifInState"] = state
		responses, err := c.call(ctx, methodCall{Name: "Email/set", ID: callID, Args: args})
		if !errors.Is(err, errStateMismatch) || attempt == 5 {
			return responses, err
		}
		target, err := c.draftTarget(ctx, draftID, false)
		if err != nil {
			return nil, err
		}
		state = target.State
	}
}

func (c *jmapClient) draftTarget(ctx context.Context, draftID string, includeContent bool) (draftTarget, error) {
	mailboxes, err := c.getMailboxes(ctx)
	if err != nil {
		return draftTarget{}, err
	}
	draftsID := ""
	for _, mailbox := range mailboxes {
		if mailbox.Role == "drafts" {
			draftsID = mailbox.ID
			break
		}
	}
	if draftsID == "" {
		return draftTarget{}, fmt.Errorf("Fastmail account has no drafts mailbox")
	}
	session, err := c.getSession(ctx)
	if err != nil {
		return draftTarget{}, err
	}
	properties := []string{"id", "mailboxIds", "keywords"}
	if includeContent {
		properties = append(properties,
			"from", "to", "cc", "bcc", "replyTo", "subject", "sentAt", "receivedAt",
			"inReplyTo", "references", "bodyStructure", "bodyValues", "attachments",
		)
	}
	arguments := map[string]any{
		"accountId":  session.PrimaryAccounts[mailCapability],
		"ids":        []string{draftID},
		"properties": properties,
	}
	if includeContent {
		// Omitting maxBodyValueBytes returns complete body values. Fastmail
		// rejects an explicit 0 with invalidArguments.
		arguments["fetchAllBodyValues"] = true
	}
	responses, err := c.call(ctx, methodCall{
		Name: "Email/get",
		ID:   "draft-target",
		Args: arguments,
	})
	if err != nil {
		return draftTarget{}, fmt.Errorf("read draft: %w", err)
	}
	var got struct {
		State string            `json:"state"`
		List  []json.RawMessage `json:"list"`
	}
	if err := json.Unmarshal(responses["draft-target"].Args, &got); err != nil {
		return draftTarget{}, fmt.Errorf("decode draft: %w", err)
	}
	if len(got.List) != 1 {
		return draftTarget{}, fmt.Errorf("draft %s not found", draftID)
	}
	var draft jmapEmail
	if err := json.Unmarshal(got.List[0], &draft); err != nil {
		return draftTarget{}, fmt.Errorf("decode draft properties: %w", err)
	}
	if !draft.Keywords["$draft"] || !draft.MailboxIDs[draftsID] {
		return draftTarget{}, fmt.Errorf("email %s is not a draft", draftID)
	}
	if got.State == "" {
		return draftTarget{}, fmt.Errorf("Fastmail did not return the draft state")
	}
	target := draftTarget{State: got.State, Attachments: draft.Attachments}
	if includeContent {
		if err := json.Unmarshal(got.List[0], &target.Email); err != nil {
			return draftTarget{}, fmt.Errorf("decode draft content: %w", err)
		}
		delete(target.Email, "id")
		// attachments is derived from bodyStructure and cannot be set with it.
		delete(target.Email, "attachments")
		for key, value := range target.Email {
			if value == nil {
				delete(target.Email, key)
			}
		}
	}
	return target, nil
}

func (c *jmapClient) sendSelf(ctx context.Context, subject string, body messageBody) (sendResult, error) {
	delivery, err := c.selfDelivery(ctx, true)
	if err != nil {
		return sendResult{}, err
	}
	self := []address{{Name: delivery.Identity.Name, Email: delivery.Identity.Email}}
	emailID, err := c.createDraftEmail(ctx, delivery, draftEmail{To: self, Subject: subject, Body: body})
	if err != nil {
		return sendResult{}, err
	}

	session, err := c.getSession(ctx)
	if err != nil {
		return sendResult{}, err
	}
	responses, err := c.callUsing(
		ctx,
		[]string{coreCapability, mailCapability, submissionCapability},
		methodCall{
			Name: "EmailSubmission/set",
			ID:   "submit",
			Args: map[string]any{
				"accountId": session.PrimaryAccounts[submissionCapability],
				"create": map[string]any{
					submissionCreationID: map[string]any{
						"identityId": delivery.Identity.ID,
						"emailId":    emailID,
						"envelope": map[string]any{
							"mailFrom": map[string]any{"email": delivery.Identity.Email},
							"rcptTo":   []map[string]any{{"email": delivery.Identity.Email}},
						},
					},
				},
				"onSuccessUpdateEmail": map[string]any{
					"#" + submissionCreationID: map[string]any{
						"mailboxIds/" + delivery.DraftsID: nil,
						"mailboxIds/" + delivery.SentID:   true,
						"keywords/$draft":                 nil,
					},
				},
			},
		},
	)
	if err != nil {
		return sendResult{}, fmt.Errorf("submit self-addressed email (draft %s was retained): %w", emailID, err)
	}
	submissionID, err := createdID(responses["submit"].Args, submissionCreationID)
	if err != nil {
		return sendResult{}, fmt.Errorf("submit self-addressed email (draft %s was retained): %w", emailID, err)
	}
	result := sendResult{
		EmailID:      emailID,
		SubmissionID: submissionID,
		Recipient:    delivery.Identity.Email,
	}
	if implicit, ok := responses["submit/implicit-error"]; ok {
		var cleanupError jmapError
		_ = json.Unmarshal(implicit.Args, &cleanupError)
		result.Warning = "message was sent, but Fastmail could not move the local copy from Drafts to Sent"
		if cleanupError.Description != "" {
			result.Warning += ": " + cleanupError.Description
		}
	} else if implicit, ok := responses["submit/implicit"]; ok {
		result.Warning = cleanupUpdateWarning(implicit, emailID)
	}
	return result, nil
}

func cleanupUpdateWarning(response methodResponse, emailID string) string {
	const warning = "message was sent, but Fastmail could not move the local copy from Drafts to Sent"
	if response.Name != "Email/set" {
		return warning + ": unexpected implicit response " + response.Name
	}
	var update setResponse
	if err := json.Unmarshal(response.Args, &update); err != nil {
		return warning + ": could not decode Fastmail's cleanup response"
	}
	if rejected, ok := update.NotUpdated[emailID]; ok {
		description := rejected.Description
		if description == "" {
			description = rejected.Type
		}
		if description != "" {
			return warning + ": " + description
		}
		return warning
	}
	if _, updated := update.Updated[emailID]; !updated {
		return warning + ": Fastmail did not confirm the cleanup update"
	}
	return ""
}

func (c *jmapClient) selfDelivery(ctx context.Context, requireSentMailbox bool) (selfDelivery, error) {
	session, err := c.getSession(ctx)
	if err != nil {
		return selfDelivery{}, err
	}
	if session.Username == "" {
		return selfDelivery{}, fmt.Errorf("Fastmail session did not identify the account username")
	}
	submissionAccountID := session.PrimaryAccounts[submissionCapability]
	if submissionAccountID == "" {
		return selfDelivery{}, fmt.Errorf("Fastmail API token does not provide the submission capability")
	}

	responses, err := c.callUsing(
		ctx,
		[]string{coreCapability, submissionCapability},
		methodCall{
			Name: "Identity/get",
			ID:   "identities",
			Args: map[string]any{
				"accountId":  submissionAccountID,
				"properties": []string{"id", "name", "email"},
			},
		},
	)
	if err != nil {
		return selfDelivery{}, err
	}
	var identities identityGetResponse
	if err := json.Unmarshal(responses["identities"].Args, &identities); err != nil {
		return selfDelivery{}, fmt.Errorf("decode Identity/get: %w", err)
	}
	var selected identity
	ownAddresses := []string{session.Username}
	for _, candidate := range identities.List {
		ownAddresses = append(ownAddresses, candidate.Email)
		if selected.ID == "" && strings.EqualFold(candidate.Email, session.Username) {
			selected = candidate
		}
	}
	if selected.ID == "" {
		return selfDelivery{}, fmt.Errorf("no sending identity exactly matches the Fastmail account username")
	}

	mailboxes, err := c.getMailboxes(ctx)
	if err != nil {
		return selfDelivery{}, err
	}
	delivery := selfDelivery{Identity: selected, OwnAddresses: ownAddresses}
	for _, candidate := range mailboxes {
		switch candidate.Role {
		case "drafts":
			delivery.DraftsID = candidate.ID
		case "sent":
			delivery.SentID = candidate.ID
		}
	}
	if delivery.DraftsID == "" {
		return selfDelivery{}, fmt.Errorf("Fastmail account has no drafts mailbox")
	}
	if requireSentMailbox && delivery.SentID == "" {
		return selfDelivery{}, fmt.Errorf("Fastmail account has no sent mailbox")
	}
	return delivery, nil
}

func (c *jmapClient) createDraftEmail(ctx context.Context, delivery selfDelivery, draft draftEmail) (string, error) {
	session, err := c.getSession(ctx)
	if err != nil {
		return "", err
	}
	from := address{Name: delivery.Identity.Name, Email: delivery.Identity.Email}
	email := map[string]any{
		"mailboxIds": map[string]bool{delivery.DraftsID: true},
		"keywords":   map[string]bool{"$draft": true, "$seen": true},
		"from":       []address{from},
		"to":         draft.To,
		"subject":    draft.Subject,
	}
	if len(draft.CC) > 0 {
		email["cc"] = draft.CC
	}
	setMessageBody(email, draft.Body, draft.Attachments)
	if len(draft.InReplyTo) > 0 {
		email["inReplyTo"] = draft.InReplyTo
	}
	if len(draft.References) > 0 {
		email["references"] = draft.References
	}
	responses, err := c.call(
		ctx,
		methodCall{
			Name: "Email/set",
			ID:   "create-draft",
			Args: map[string]any{
				"accountId": session.PrimaryAccounts[mailCapability],
				"create": map[string]any{
					draftCreationID: email,
				},
			},
		},
	)
	if err != nil {
		return "", fmt.Errorf("create draft: %w", err)
	}
	emailID, err := createdID(responses["create-draft"].Args, draftCreationID)
	if err != nil {
		return "", fmt.Errorf("create draft: %w", err)
	}
	return emailID, nil
}

// setMessageBody replaces the email body with body and the given attachments.
func setMessageBody(email map[string]any, body messageBody, attachments []draftAttachment) {
	var structure map[string]any
	if body.HTML == "" {
		structure = map[string]any{
			"partId": "text",
			"type":   "text/plain",
		}
		email["bodyValues"] = map[string]any{
			"text": map[string]string{"value": body.Plain},
		}
	} else {
		structure = map[string]any{
			"type": "multipart/alternative",
			"subParts": []any{
				map[string]any{"partId": "text", "type": "text/plain"},
				map[string]any{"partId": "html", "type": "text/html"},
			},
		}
		email["bodyValues"] = map[string]any{
			"text": map[string]string{"value": body.Plain},
			"html": map[string]string{"value": body.HTML},
		}
	}
	email["bodyStructure"] = withAttachmentParts(structure, attachments)
}

func bodyValuesOf(email map[string]any) map[string]any {
	values, _ := email["bodyValues"].(map[string]any)
	return values
}

func sanitizeDraftBody(email map[string]any) {
	structure, _ := email["bodyStructure"].(map[string]any)
	sanitizeDraftBodyPart(structure, bodyValuesOf(email))
	sanitizeBodyValues(email)
}

// sanitizeBodyValues drops read-only flags from fetched body values so they
// can be used when creating a replacement email.
func sanitizeBodyValues(email map[string]any) {
	for _, raw := range bodyValuesOf(email) {
		if value, ok := raw.(map[string]any); ok {
			delete(value, "isEncodingProblem")
			delete(value, "isTruncated")
		}
	}
}

func sanitizeDraftBodyPart(part map[string]any, bodyValues map[string]any) {
	if part == nil {
		return
	}
	for key, value := range part {
		if value == nil {
			delete(part, key)
		}
	}
	partID, _ := part["partId"].(string)
	_, hasBodyValue := bodyValues[partID]
	if partID != "" && hasBodyValue {
		delete(part, "blobId")
		delete(part, "size")
		delete(part, "charset")
	} else if _, hasBlob := part["blobId"]; hasBlob {
		delete(part, "partId")
		delete(part, "size")
	}
	subParts, _ := part["subParts"].([]any)
	for _, raw := range subParts {
		child, _ := raw.(map[string]any)
		sanitizeDraftBodyPart(child, bodyValues)
	}
}

func newHTMLMessageBody(value string) messageBody {
	return messageBody{
		Plain: htmlToPlainText(value),
		HTML:  wrapHTMLDocument(value),
	}
}

func wrapHTMLDocument(value string) string {
	lower := strings.ToLower(value)
	if strings.Contains(lower, "<html") {
		return value
	}
	return "<!DOCTYPE html><html><head><title></title></head><body>" + value + "</body></html>"
}

func htmlToPlainText(value string) string {
	var output strings.Builder
	skipTag := ""
	for position := 0; position < len(value); {
		if value[position] != '<' {
			end := strings.IndexByte(value[position:], '<')
			if end < 0 {
				end = len(value) - position
			}
			if skipTag == "" {
				output.WriteString(html.UnescapeString(value[position : position+end]))
			}
			position += end
			continue
		}
		if strings.HasPrefix(value[position:], "<!--") {
			end := strings.Index(value[position+4:], "-->")
			if end < 0 {
				break
			}
			position += end + 7
			continue
		}
		end := htmlTagEnd(value, position+1)
		if end < 0 {
			if skipTag == "" {
				output.WriteString(html.UnescapeString(value[position:]))
			}
			break
		}
		tag, closing := htmlTagName(value[position+1 : end])
		if skipTag != "" {
			if closing && tag == skipTag {
				skipTag = ""
			}
			position = end + 1
			continue
		}
		if !closing && (tag == "head" || tag == "script" || tag == "style") {
			skipTag = tag
			position = end + 1
			continue
		}
		switch tag {
		case "br":
			output.WriteByte('\n')
		case "li":
			if !closing {
				writeTextBoundary(&output)
				output.WriteString("- ")
			} else {
				writeTextBoundary(&output)
			}
		case "div", "p", "blockquote", "tr", "h1", "h2", "h3", "h4", "h5", "h6":
			if closing {
				output.WriteByte('\n')
			}
		}
		position = end + 1
	}
	return cleanPlainText(output.String())
}

func htmlTagEnd(value string, start int) int {
	var quote byte
	for index := start; index < len(value); index++ {
		char := value[index]
		if quote != 0 {
			if char == quote {
				quote = 0
			}
			continue
		}
		if char == '\'' || char == '"' {
			quote = char
			continue
		}
		if char == '>' {
			return index
		}
	}
	return -1
}

func htmlTagName(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	closing := strings.HasPrefix(raw, "/")
	if closing {
		raw = strings.TrimSpace(strings.TrimPrefix(raw, "/"))
	}
	end := 0
	for end < len(raw) {
		r := rune(raw[end])
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			break
		}
		end++
	}
	return strings.ToLower(raw[:end]), closing
}

func writeTextBoundary(output *strings.Builder) {
	if output.Len() == 0 {
		return
	}
	value := output.String()
	if value[len(value)-1] != '\n' {
		output.WriteByte('\n')
	}
}

func cleanPlainText(value string) string {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	value = strings.ReplaceAll(value, "\r", "\n")
	value = strings.ReplaceAll(value, "\u00a0", " ")
	lines := strings.Split(value, "\n")
	cleaned := make([]string, 0, len(lines))
	blank := false
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			if len(cleaned) == 0 || blank {
				continue
			}
			blank = true
			cleaned = append(cleaned, "")
			continue
		}
		blank = false
		cleaned = append(cleaned, line)
	}
	for len(cleaned) > 0 && cleaned[len(cleaned)-1] == "" {
		cleaned = cleaned[:len(cleaned)-1]
	}
	return strings.Join(cleaned, "\n")
}

func replySubject(subject string) string {
	trimmed := strings.TrimSpace(subject)
	if strings.HasPrefix(strings.ToLower(trimmed), "re:") {
		return trimmed
	}
	if trimmed == "" {
		return "Re:"
	}
	return "Re: " + trimmed
}

func appendUnique(values []string, additions ...string) []string {
	seen := make(map[string]struct{}, len(values)+len(additions))
	result := make([]string, 0, len(values)+len(additions))
	for _, value := range append(values, additions...) {
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

func createdID(raw json.RawMessage, creationID string) (string, error) {
	var response setResponse
	if err := json.Unmarshal(raw, &response); err != nil {
		return "", fmt.Errorf("decode set response: %w", err)
	}
	if created := response.Created[creationID]; created.ID != "" {
		return created.ID, nil
	}
	if rejected, ok := response.NotCreated[creationID]; ok {
		description := rejected.Description
		if description == "" {
			description = rejected.Type
		}
		return "", fmt.Errorf("Fastmail rejected creation: %s", description)
	}
	return "", fmt.Errorf("Fastmail response did not contain a created object")
}

func newSetState(raw json.RawMessage) (string, error) {
	var response setResponse
	if err := json.Unmarshal(raw, &response); err != nil {
		return "", fmt.Errorf("decode set response: %w", err)
	}
	if response.NewState == "" {
		return "", fmt.Errorf("Fastmail response did not contain the new email state")
	}
	return response.NewState, nil
}

func destroyedObject(raw json.RawMessage, objectID string) error {
	var response setResponse
	if err := json.Unmarshal(raw, &response); err != nil {
		return fmt.Errorf("decode set response: %w", err)
	}
	for _, destroyed := range response.Destroyed {
		if destroyed == objectID {
			return nil
		}
	}
	if rejected, ok := response.NotDestroyed[objectID]; ok {
		return fmt.Errorf("Fastmail rejected deletion: %s", setErrorDescription(rejected))
	}
	return fmt.Errorf("Fastmail response did not confirm the deletion")
}

func setErrorDescription(rejected setError) string {
	if rejected.Description != "" {
		return rejected.Description
	}
	if rejected.Type != "" {
		return rejected.Type
	}
	return "unknown error"
}
