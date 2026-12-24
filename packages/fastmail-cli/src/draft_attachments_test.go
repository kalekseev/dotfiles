package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const fakeSelfAddress = "me@example.com"

// fakeMailServer is a small JMAP server that mimics the Fastmail behaviour the
// draft commands depend on, including argument validation that Fastmail does.
type fakeMailServer struct {
	t          *testing.T
	server     *httptest.Server
	identities []map[string]any
	emails     map[string]map[string]any
	uploads    []fakeUpload
	created    []map[string]any
	getArgs    []map[string]any
	destroyed  []string
	setCalls   int
	// mismatches is how many Email/set calls fail because new mail arrived.
	mismatches int
	// onMismatch runs when one of them fails.
	onMismatch func()
}

type fakeUpload struct {
	ContentType string
	Body        []byte
}

func newFakeMailServer(t *testing.T) (*fakeMailServer, *jmapClient) {
	t.Helper()
	fake := &fakeMailServer{
		t: t,
		identities: []map[string]any{
			{"id": "identity-id", "name": "Me", "email": fakeSelfAddress},
			{"id": "alias-id", "name": "Me", "email": "*@me.example"},
		},
		emails: map[string]map[string]any{},
	}
	fake.server = httptest.NewServer(http.HandlerFunc(fake.handle))
	t.Cleanup(fake.server.Close)

	client := newJMAPClient("test-token", t.TempDir())
	client.sessionURL = fake.server.URL + "/session"
	client.allowTestServer = true
	client.httpClient = fake.server.Client()
	return fake, client
}

func (fake *fakeMailServer) handle(w http.ResponseWriter, r *http.Request) {
	t := fake.t
	if r.Header.Get("Authorization") != "Bearer test-token" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch {
	case r.URL.Path == "/session":
		writeTestJSON(t, w, map[string]any{
			"apiUrl":      fake.server.URL + "/api",
			"downloadUrl": fake.server.URL + "/download/{accountId}/{blobId}/{name}?type={type}",
			"uploadUrl":   fake.server.URL + "/upload/{accountId}/",
			"username":    fakeSelfAddress,
			"primaryAccounts": map[string]string{
				mailCapability:       "mail-account",
				submissionCapability: "submission-account",
			},
		})
		return
	case r.URL.Path == "/upload/mail-account/":
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		fake.uploads = append(fake.uploads, fakeUpload{ContentType: r.Header.Get("Content-Type"), Body: body})
		w.WriteHeader(http.StatusCreated)
		writeTestJSON(t, w, map[string]any{
			"accountId": "mail-account",
			"blobId":    fmt.Sprintf("uploaded-blob-%d", len(fake.uploads)),
			"type":      r.Header.Get("Content-Type"),
			"size":      len(body),
		})
		return
	case r.URL.Path != "/api":
		http.NotFound(w, r)
		return
	}

	var request struct {
		MethodCalls []json.RawMessage `json:"methodCalls"`
	}
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		t.Error(err)
		return
	}
	var tuple []json.RawMessage
	if err := json.Unmarshal(request.MethodCalls[0], &tuple); err != nil {
		t.Error(err)
		return
	}
	var methodName, callID string
	_ = json.Unmarshal(tuple[0], &methodName)
	_ = json.Unmarshal(tuple[2], &callID)
	var args map[string]any
	_ = json.Unmarshal(tuple[1], &args)

	respond := func(name string, value any) {
		writeTestJSON(t, w, map[string]any{"methodResponses": []any{[]any{name, value, callID}}})
	}
	switch methodName {
	case "Identity/get":
		respond("Identity/get", map[string]any{"list": fake.identities})
	case "Mailbox/get":
		respond("Mailbox/get", map[string]any{"list": []any{
			map[string]any{"id": "drafts-id", "name": "Drafts", "role": "drafts"},
			map[string]any{"id": "sent-id", "name": "Sent", "role": "sent"},
		}})
	case "Email/get":
		fake.getArgs = append(fake.getArgs, args)
		// Fastmail rejects a non-positive maxBodyValueBytes.
		if value, ok := args["maxBodyValueBytes"]; ok {
			if number, _ := value.(float64); number <= 0 {
				respond("error", map[string]any{"type": "invalidArguments"})
				return
			}
		}
		ids, _ := args["ids"].([]any)
		list := []any{}
		for _, raw := range ids {
			id, _ := raw.(string)
			if email, ok := fake.emails[id]; ok {
				list = append(list, cloneJSON(t, email))
			}
		}
		respond("Email/get", map[string]any{"state": "state-1", "list": list})
	case "Email/set":
		fake.setCalls++
		if fake.mismatches > 0 {
			fake.mismatches--
			if fake.onMismatch != nil {
				fake.onMismatch()
			}
			respond("error", map[string]any{"type": "stateMismatch"})
			return
		}
		result := map[string]any{"newState": "state-2"}
		if create, ok := args["create"].(map[string]any); ok {
			created := map[string]any{}
			for creationID, raw := range create {
				email, _ := raw.(map[string]any)
				if problem := invalidCreatedEmail(email); problem != "" {
					result["notCreated"] = map[string]any{creationID: map[string]any{
						"type": "invalidProperties", "description": problem,
					}}
					continue
				}
				fake.created = append(fake.created, email)
				created[creationID] = map[string]any{"id": fmt.Sprintf("created-%d", len(fake.created))}
			}
			result["created"] = created
		}
		if destroy, ok := args["destroy"].([]any); ok {
			destroyed := []string{}
			for _, raw := range destroy {
				id, _ := raw.(string)
				destroyed = append(destroyed, id)
				fake.destroyed = append(fake.destroyed, id)
			}
			result["destroyed"] = destroyed
		}
		respond("Email/set", result)
	default:
		t.Errorf("unexpected method %q", methodName)
		http.Error(w, "unexpected method", http.StatusBadRequest)
	}
}

// invalidCreatedEmail applies the RFC 8621 creation rules that a replacement
// draft built from Email/get output can easily break.
func invalidCreatedEmail(email map[string]any) string {
	for _, forbidden := range []string{"id", "attachments", "hasAttachment", "textBody", "htmlBody", "blobId", "threadId", "size"} {
		if _, ok := email[forbidden]; ok {
			return "server-set property " + forbidden
		}
	}
	values, _ := email["bodyValues"].(map[string]any)
	for _, raw := range values {
		value, _ := raw.(map[string]any)
		if value["isTruncated"] == true || value["isEncodingProblem"] == true {
			return "body value flags"
		}
	}
	structure, _ := email["bodyStructure"].(map[string]any)
	if structure == nil {
		return "missing bodyStructure"
	}
	return invalidCreatedPart(structure, values)
}

func invalidCreatedPart(part map[string]any, values map[string]any) string {
	subParts, isMultipart := part["subParts"].([]any)
	if isMultipart {
		for _, raw := range subParts {
			child, _ := raw.(map[string]any)
			if problem := invalidCreatedPart(child, values); problem != "" {
				return problem
			}
		}
		return ""
	}
	partID, hasPartID := part["partId"].(string)
	_, hasBlob := part["blobId"]
	if hasPartID == hasBlob {
		return "part needs exactly one of partId or blobId"
	}
	if hasPartID {
		if _, ok := values[partID]; !ok {
			return "partId without body value"
		}
		if _, ok := part["charset"]; ok {
			return "charset on partId part"
		}
	}
	if _, ok := part["size"]; ok {
		return "size on body part"
	}
	return ""
}

func cloneJSON(t *testing.T, value map[string]any) map[string]any {
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var clone map[string]any
	if err := json.Unmarshal(data, &clone); err != nil {
		t.Fatal(err)
	}
	return clone
}

// plainDraft has the shape Fastmail returns for a plain-text draft created by
// `fastmail draft --to ... --body-file ...`.
func plainDraft() map[string]any {
	return map[string]any{
		"id":         "plain-draft",
		"mailboxIds": map[string]any{"drafts-id": true},
		"keywords":   map[string]any{"$draft": true, "$seen": true},
		"from":       []any{map[string]any{"name": "Me", "email": fakeSelfAddress}},
		"to":         []any{map[string]any{"name": nil, "email": "x@y.example"}},
		"cc":         nil,
		"bcc":        nil,
		"replyTo":    nil,
		"subject":    "S",
		"sentAt":     "2026-10-08T03:12:36-04:00",
		"receivedAt": "2026-10-08T07:12:36Z",
		"inReplyTo":  nil,
		"references": nil,
		"bodyStructure": map[string]any{
			"blobId": "G-text", "charset": "us-ascii", "cid": nil, "disposition": nil,
			"language": nil, "location": nil, "name": nil, "partId": "1",
			"size": 12, "type": "text/plain",
		},
		"bodyValues": map[string]any{
			"1": map[string]any{"value": "Old body", "isEncodingProblem": false, "isTruncated": false},
		},
		"attachments": []any{},
	}
}

// attachedDraft is a draft with a text body and one PDF attachment.
func attachedDraft() map[string]any {
	pdf := map[string]any{
		"partId": "2", "blobId": "G-pdf", "type": "application/pdf", "name": "report.pdf",
		"size": 2048, "disposition": "attachment", "charset": nil, "cid": nil,
		"language": nil, "location": nil,
	}
	email := plainDraft()
	email["id"] = "attached-draft"
	email["bodyStructure"] = map[string]any{
		"partId": nil, "blobId": nil, "type": "multipart/mixed", "size": 0,
		"subParts": []any{
			map[string]any{
				"partId": "1", "blobId": "G-text", "type": "text/plain", "charset": "utf-8",
				"size": 8, "disposition": nil, "name": nil, "cid": nil,
			},
			pdf,
		},
	}
	email["attachments"] = []any{pdf}
	return email
}

func writeTempFile(t *testing.T, name string, content []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func subPartsOf(t *testing.T, part map[string]any) []map[string]any {
	t.Helper()
	raw, _ := part["subParts"].([]any)
	result := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		child, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("subPart is not an object: %#v", item)
		}
		result = append(result, child)
	}
	return result
}

// Regression: `draft edit DRAFT_ID --body-file f.txt` on a plain-text draft
// failed with "Fastmail rejected draft-target: invalidArguments" because the
// draft read sent maxBodyValueBytes: 0.
func TestDraftEditBodyOnPlainTextDraft(t *testing.T) {
	fake, client := newFakeMailServer(t)
	fake.emails["plain-draft"] = plainDraft()

	result, err := client.editDraft(context.Background(), "plain-draft", draftChanges{
		Body: &messageBody{Plain: "New body"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(fake.getArgs) != 1 {
		t.Fatalf("expected one Email/get, got %d", len(fake.getArgs))
	}
	if _, sent := fake.getArgs[0]["maxBodyValueBytes"]; sent {
		t.Fatalf("draft read sent maxBodyValueBytes: %+v", fake.getArgs[0])
	}
	if result.ID != "created-1" || result.ReplacedID != "plain-draft" || result.Warning != "" {
		t.Fatalf("unexpected edit result: %+v", result)
	}
	if len(fake.created) != 1 {
		t.Fatalf("expected one replacement, got %d", len(fake.created))
	}
	replacement := fake.created[0]
	structure := replacement["bodyStructure"].(map[string]any)
	if structure["type"] != "text/plain" || structure["partId"] != "text" {
		t.Fatalf("unexpected replacement structure: %+v", structure)
	}
	values := replacement["bodyValues"].(map[string]any)
	if values["text"].(map[string]any)["value"] != "New body" {
		t.Fatalf("unexpected replacement body: %+v", values)
	}
	for key, value := range replacement {
		if value == nil {
			t.Errorf("replacement keeps null property %q", key)
		}
	}
	if replacement["subject"] != "S" || replacement["inReplyTo"] != nil {
		t.Fatalf("replacement changed other fields: %+v", replacement)
	}
	if len(fake.destroyed) != 1 || fake.destroyed[0] != "plain-draft" {
		t.Fatalf("original draft was not replaced: %+v", fake.destroyed)
	}

	// A subject-only edit keeps the fetched body structure, minus server-set fields.
	fake.created = nil
	subject := "New subject"
	if _, err := client.editDraft(context.Background(), "plain-draft", draftChanges{Subject: &subject}); err != nil {
		t.Fatal(err)
	}
	kept := fake.created[0]["bodyStructure"].(map[string]any)
	if kept["partId"] != "1" || kept["blobId"] != nil || kept["cid"] != nil {
		t.Fatalf("subject edit did not sanitize the body: %+v", kept)
	}
}

func TestDraftCreateUploadsAttachments(t *testing.T) {
	fake, client := newFakeMailServer(t)
	pdfPath := writeTempFile(t, "report.pdf", []byte("%PDF-1.7\nfake pdf"))
	textPath := writeTempFile(t, "notes.txt", []byte("Привет, notes"))
	pngPath := writeTempFile(t, "image-without-extension", append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 32)...))

	files, err := inspectAttachments([]string{pdfPath, textPath, pngPath})
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.createDraft(context.Background(), draftRequest{
		To:          []address{{Email: "alice@example.org"}},
		CC:          []address{{Email: "carol@example.org"}},
		Subject:     "With files",
		Body:        messageBody{Plain: "See attached"},
		Attachments: files,
	})
	if err != nil {
		t.Fatal(err)
	}

	wantTypes := []string{"application/pdf", "text/plain", "image/png"}
	if len(fake.uploads) != 3 {
		t.Fatalf("expected 3 uploads, got %d", len(fake.uploads))
	}
	for index, upload := range fake.uploads {
		if upload.ContentType != wantTypes[index] {
			t.Errorf("upload %d content type %q, want %q", index, upload.ContentType, wantTypes[index])
		}
	}
	if !bytes.Equal(fake.uploads[0].Body, []byte("%PDF-1.7\nfake pdf")) {
		t.Fatalf("uploaded PDF bytes changed: %q", fake.uploads[0].Body)
	}

	created := fake.created[0]
	if cc, _ := created["cc"].([]any); len(cc) != 1 {
		t.Fatalf("draft is missing Cc: %+v", created["cc"])
	}
	structure := created["bodyStructure"].(map[string]any)
	if structure["type"] != "multipart/mixed" {
		t.Fatalf("attachments were not wrapped in multipart/mixed: %+v", structure)
	}
	parts := subPartsOf(t, structure)
	if len(parts) != 4 || parts[0]["partId"] != "text" {
		t.Fatalf("unexpected parts: %+v", parts)
	}
	wantNames := []string{"report.pdf", "notes.txt", "image-without-extension"}
	for index, part := range parts[1:] {
		if part["blobId"] != fmt.Sprintf("uploaded-blob-%d", index+1) || part["name"] != wantNames[index] ||
			part["type"] != wantTypes[index] || part["disposition"] != "attachment" {
			t.Errorf("unexpected attachment part %d: %+v", index, part)
		}
	}
	if parts[2]["charset"] != "utf-8" {
		t.Errorf("UTF-8 text attachment has no charset: %+v", parts[2])
	}
	if len(result.Attachments) != 3 || result.Attachments[0].Name != "report.pdf" || len(result.CC) != 1 {
		t.Fatalf("unexpected draft result: %+v", result)
	}
}

func TestDraftEditBodyKeepsAttachments(t *testing.T) {
	fake, client := newFakeMailServer(t)
	fake.emails["attached-draft"] = attachedDraft()

	result, err := client.editDraft(context.Background(), "attached-draft", draftChanges{
		Body: &messageBody{Plain: "Updated body"},
	})
	if err != nil {
		t.Fatal(err)
	}
	structure := fake.created[0]["bodyStructure"].(map[string]any)
	parts := subPartsOf(t, structure)
	if structure["type"] != "multipart/mixed" || len(parts) != 2 {
		t.Fatalf("unexpected replacement structure: %+v", structure)
	}
	if parts[0]["partId"] != "text" || parts[1]["blobId"] != "G-pdf" || parts[1]["name"] != "report.pdf" || parts[1]["type"] != "application/pdf" {
		t.Fatalf("attachment was not kept: %+v", parts)
	}
	if strings.Join(result.Updated, ",") != "body" {
		t.Fatalf("unexpected updated fields: %+v", result.Updated)
	}
	if len(result.Attachments) != 1 || result.Attachments[0].BlobID != "G-pdf" || result.Attachments[0].Size != 2048 {
		t.Fatalf("result does not list the kept attachment: %+v", result.Attachments)
	}

	// HTML body replacement keeps attachments as well.
	fake.created = nil
	if _, err := client.editDraft(context.Background(), "attached-draft", draftChanges{
		Body: ptr(newHTMLMessageBody("<div>Rich</div>")),
	}); err != nil {
		t.Fatal(err)
	}
	parts = subPartsOf(t, fake.created[0]["bodyStructure"].(map[string]any))
	if len(parts) != 2 || parts[0]["type"] != "multipart/alternative" || parts[1]["blobId"] != "G-pdf" {
		t.Fatalf("HTML replacement lost the attachment: %+v", parts)
	}
}

func TestDraftEditAddsAndRemovesAttachments(t *testing.T) {
	fake, client := newFakeMailServer(t)
	fake.emails["attached-draft"] = attachedDraft()
	files, err := inspectAttachments([]string{writeTempFile(t, "budget.xlsx", []byte("PK\x03\x04fake"))})
	if err != nil {
		t.Fatal(err)
	}

	result, err := client.editDraft(context.Background(), "attached-draft", draftChanges{
		Attachments:       files,
		RemoveAttachments: []string{"REPORT.pdf"},
	})
	if err != nil {
		t.Fatal(err)
	}
	structure := fake.created[0]["bodyStructure"].(map[string]any)
	parts := subPartsOf(t, structure)
	if structure["type"] != "multipart/mixed" || len(parts) != 2 {
		t.Fatalf("unexpected structure: %+v", structure)
	}
	if parts[0]["partId"] != "1" || parts[1]["blobId"] != "uploaded-blob-1" || parts[1]["name"] != "budget.xlsx" {
		t.Fatalf("unexpected parts: %+v", parts)
	}
	if strings.Join(result.Updated, ",") != "attachments" {
		t.Fatalf("unexpected updated fields: %+v", result.Updated)
	}
	if len(result.Attachments) != 1 || result.Attachments[0].Name != "budget.xlsx" {
		t.Fatalf("unexpected attachments: %+v", result.Attachments)
	}

	// Removing the only attachment by id leaves just the text body.
	fake.created = nil
	if _, err := client.editDraft(context.Background(), "attached-draft", draftChanges{RemoveAttachments: []string{"G-pdf"}}); err != nil {
		t.Fatal(err)
	}
	structure = fake.created[0]["bodyStructure"].(map[string]any)
	if structure["type"] != "text/plain" || structure["partId"] != "1" {
		t.Fatalf("removal did not collapse to the text body: %+v", structure)
	}

	// Unknown attachments fail before any change.
	setCalls := fake.setCalls
	if _, err := client.editDraft(context.Background(), "attached-draft", draftChanges{RemoveAttachments: []string{"missing.pdf"}}); err == nil || !strings.Contains(err.Error(), "report.pdf") {
		t.Fatalf("unknown attachment removal returned %v", err)
	}
	if fake.setCalls != setCalls {
		t.Fatal("failed removal still changed mail")
	}
}

func TestDraftEditRetriesWhenNewMailArrives(t *testing.T) {
	fake, client := newFakeMailServer(t)
	fake.emails["attached-draft"] = attachedDraft()
	fake.mismatches = 2

	result, err := client.editDraft(context.Background(), "attached-draft", draftChanges{Subject: ptr("New")})
	if err != nil {
		t.Fatal(err)
	}
	if len(fake.created) != 1 || strings.Join(fake.destroyed, ",") != "attached-draft" || result.Warning != "" {
		t.Fatalf("unexpected edit: created %d, destroyed %v, warning %q", len(fake.created), fake.destroyed, result.Warning)
	}
}

func TestDraftEditStopsWhenTheDraftIsGone(t *testing.T) {
	fake, client := newFakeMailServer(t)
	fake.emails["attached-draft"] = attachedDraft()
	fake.mismatches = 1
	fake.onMismatch = func() { delete(fake.emails, "attached-draft") }

	_, err := client.editDraft(context.Background(), "attached-draft", draftChanges{Subject: ptr("New")})
	if err == nil || !strings.Contains(err.Error(), "not found") || len(fake.created) != 0 {
		t.Fatalf("edited a draft that was gone: %v, created %d", err, len(fake.created))
	}
}

func TestReplyDraftRecipients(t *testing.T) {
	fake, client := newFakeMailServer(t)
	fake.emails["sent-by-me"] = map[string]any{
		"id":         "sent-by-me",
		"from":       []any{map[string]any{"name": "Me", "email": "ME@example.com"}},
		"to":         []any{map[string]any{"email": "alice@example.org"}, map[string]any{"email": "bob@example.org"}},
		"cc":         []any{map[string]any{"email": "carol@example.org"}, map[string]any{"email": fakeSelfAddress}},
		"subject":    "Plan",
		"messageId":  []string{"sent@example.com"},
		"references": []string{"root@example.com"},
	}
	fake.emails["sent-by-alias"] = map[string]any{
		"id":        "sent-by-alias",
		"from":      []any{map[string]any{"email": "sales@me.example"}},
		"replyTo":   []any{map[string]any{"email": "sales@me.example"}},
		"to":        []any{map[string]any{"email": "dave@example.org"}},
		"subject":   "Offer",
		"messageId": []string{"alias@example.com"},
	}
	fake.emails["received"] = map[string]any{
		"id":        "received",
		"from":      []any{map[string]any{"email": "erin@example.org"}},
		"to":        []any{map[string]any{"email": fakeSelfAddress}, map[string]any{"email": "frank@example.org"}},
		"cc":        []any{map[string]any{"email": "grace@example.org"}, map[string]any{"email": "erin@example.org"}},
		"subject":   "Question",
		"messageId": []string{"received@example.org"},
	}
	emails := func(addresses []address) string {
		values := make([]string, 0, len(addresses))
		for _, value := range addresses {
			values = append(values, value.Email)
		}
		return strings.Join(values, ",")
	}
	body := messageBody{Plain: "Reply"}

	own, err := client.createReplyDraft(context.Background(), replyRequest{EmailID: "sent-by-me", Body: body})
	if err != nil {
		t.Fatal(err)
	}
	if emails(own.To) != "alice@example.org,bob@example.org" || emails(own.CC) != "carol@example.org" {
		t.Fatalf("reply to own message went to %q cc %q", emails(own.To), emails(own.CC))
	}
	created := fake.created[0]
	if refs, _ := created["references"].([]any); len(refs) != 2 || refs[1] != "sent@example.com" {
		t.Fatalf("reply lost threading: %+v", created["references"])
	}

	alias, err := client.createReplyDraft(context.Background(), replyRequest{EmailID: "sent-by-alias", Body: body})
	if err != nil {
		t.Fatal(err)
	}
	if emails(alias.To) != "dave@example.org" {
		t.Fatalf("reply to wildcard identity message went to %q", emails(alias.To))
	}

	plain, err := client.createReplyDraft(context.Background(), replyRequest{EmailID: "received", Body: body})
	if err != nil {
		t.Fatal(err)
	}
	if emails(plain.To) != "erin@example.org" || len(plain.CC) != 0 {
		t.Fatalf("plain reply went to %q cc %q", emails(plain.To), emails(plain.CC))
	}

	all, err := client.createReplyDraft(context.Background(), replyRequest{EmailID: "received", Body: body, ReplyAll: true})
	if err != nil {
		t.Fatal(err)
	}
	if emails(all.To) != "erin@example.org" || emails(all.CC) != "frank@example.org,grace@example.org" {
		t.Fatalf("reply-all went to %q cc %q", emails(all.To), emails(all.CC))
	}

	fake.created = nil
	override, err := client.createReplyDraft(context.Background(), replyRequest{
		EmailID: "received",
		Body:    body,
		To:      []address{{Email: "henry@example.org"}},
		CC:      []address{{Email: "ivy@example.org"}, {Email: "henry@example.org"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if emails(override.To) != "henry@example.org" || emails(override.CC) != "ivy@example.org" {
		t.Fatalf("override went to %q cc %q", emails(override.To), emails(override.CC))
	}
	if inReplyTo, _ := fake.created[0]["inReplyTo"].([]any); len(inReplyTo) != 1 || inReplyTo[0] != "received@example.org" {
		t.Fatalf("override reply lost In-Reply-To: %+v", fake.created[0]["inReplyTo"])
	}
	if fake.created[0]["subject"] != "Re: Question" {
		t.Fatalf("override reply subject: %+v", fake.created[0]["subject"])
	}
}

func TestInspectAttachmentRejectsUnsafeInputs(t *testing.T) {
	dir := t.TempDir()
	if _, err := inspectAttachments([]string{dir}); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Fatalf("directory attachment returned %v", err)
	}
	if _, err := inspectAttachments([]string{filepath.Join(dir, "missing.pdf")}); err == nil {
		t.Fatal("missing attachment was accepted")
	}

	large := filepath.Join(dir, "large.bin")
	file, err := os.Create(large)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(maxDraftAttachmentBytes + 1); err != nil {
		t.Fatal(err)
	}
	file.Close()
	if _, err := inspectAttachments([]string{large}); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("oversized attachment returned %v", err)
	}

	half := filepath.Join(dir, "half.bin")
	file, err = os.Create(half)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(maxDraftAttachmentBytes/2 + 1); err != nil {
		t.Fatal(err)
	}
	file.Close()
	if _, err := inspectAttachments([]string{half, half}); err == nil || !strings.Contains(err.Error(), "total") {
		t.Fatalf("oversized attachment total returned %v", err)
	}
}

func TestDetectAttachmentType(t *testing.T) {
	tests := []struct {
		name string
		head []byte
		want string
	}{
		{"a.PDF", nil, "application/pdf"},
		{"sheet.xlsx", []byte("PK"), "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"},
		{"photo", []byte("\xff\xd8\xff\xe0"), "image/jpeg"},
		{"empty", nil, "application/octet-stream"},
		{"notes", []byte("plain words"), "text/plain"},
	}
	for _, test := range tests {
		if got := detectAttachmentType(test.name, test.head); got != test.want {
			t.Errorf("detectAttachmentType(%q) = %q, want %q", test.name, got, test.want)
		}
	}
}

func TestDraftAttachFlagIsCheckedBeforeCredentialStoreAccess(t *testing.T) {
	err := run(
		context.Background(),
		[]string{"draft", "--to", "a@example.org", "--subject", "S", "--body", "B", "--attach", t.TempDir()},
		strings.NewReader(""),
		&bytes.Buffer{},
		&bytes.Buffer{},
	)
	if err == nil || !strings.Contains(err.Error(), "directory") {
		t.Fatalf("directory attachment returned %v", err)
	}
	err = run(
		context.Background(),
		[]string{"draft", "edit", "DRAFT", "--attach", filepath.Join(t.TempDir(), "missing")},
		strings.NewReader(""),
		&bytes.Buffer{},
		&bytes.Buffer{},
	)
	if err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Fatalf("missing attachment returned %v", err)
	}
}

func ptr[T any](value T) *T {
	return &value
}
