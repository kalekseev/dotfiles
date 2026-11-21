package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// maxDraftAttachmentBytes limits the total size of all attachments on one
	// draft. Base64 encoding makes the final message about a third larger, so
	// this keeps typical drafts below common 35 MB receiving limits.
	maxDraftAttachmentBytes = 25 * 1024 * 1024
	maxDraftAttachments     = 20
	uploadTimeout           = 5 * time.Minute
)

// localAttachment is a caller-supplied file that has been checked but not
// uploaded yet.
type localAttachment struct {
	Path    string
	Name    string
	Type    string
	Charset string
	Size    int64
}

// draftAttachment is an attachment body part that references an uploaded or
// existing blob.
type draftAttachment struct {
	BlobID      string
	Name        string
	Type        string
	Charset     string
	Disposition string
	CID         string
	Size        int64
}

type uploadResponse struct {
	AccountID string `json:"accountId"`
	BlobID    string `json:"blobId"`
	Type      string `json:"type"`
	Size      int64  `json:"size"`
}

type stringList []string

func (values *stringList) String() string {
	return ""
}

func (values *stringList) Set(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return fmt.Errorf("value must not be empty")
	}
	*values = append(*values, raw)
	return nil
}

// inspectAttachments checks every local file before any network access.
func inspectAttachments(paths []string) ([]localAttachment, error) {
	if len(paths) > maxDraftAttachments {
		return nil, fmt.Errorf("a draft accepts at most %d attachments", maxDraftAttachments)
	}
	result := make([]localAttachment, 0, len(paths))
	var total int64
	for _, path := range paths {
		file, err := inspectAttachment(path)
		if err != nil {
			return nil, err
		}
		total += file.Size
		if total > maxDraftAttachmentBytes {
			return nil, fmt.Errorf(
				"attachments total %s, which exceeds the %s limit per draft",
				formatBytes(total), formatBytes(maxDraftAttachmentBytes),
			)
		}
		result = append(result, file)
	}
	return result, nil
}

func inspectAttachment(path string) (localAttachment, error) {
	info, err := os.Stat(path)
	if err != nil {
		return localAttachment{}, fmt.Errorf("attachment: %w", err)
	}
	if info.IsDir() {
		return localAttachment{}, fmt.Errorf("attachment %s is a directory; attach regular files only", path)
	}
	if !info.Mode().IsRegular() {
		return localAttachment{}, fmt.Errorf("attachment %s is not a regular file", path)
	}
	if info.Size() > maxDraftAttachmentBytes {
		return localAttachment{}, fmt.Errorf(
			"attachment %s is %s, which exceeds the %s limit per draft",
			path, formatBytes(info.Size()), formatBytes(maxDraftAttachmentBytes),
		)
	}
	file, err := os.Open(path)
	if err != nil {
		return localAttachment{}, fmt.Errorf("attachment: %w", err)
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return localAttachment{}, fmt.Errorf("attachment: %w", err)
	}
	if !opened.Mode().IsRegular() || opened.Size() != info.Size() {
		return localAttachment{}, fmt.Errorf("attachment %s changed while it was being checked", path)
	}
	head := make([]byte, 512)
	n, err := io.ReadFull(file, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return localAttachment{}, fmt.Errorf("read attachment %s: %w", path, err)
	}
	head = head[:n]

	name := sanitizeFilename(filepath.Base(path))
	attachment := localAttachment{
		Path: path,
		Name: name,
		Type: detectAttachmentType(name, head),
		Size: info.Size(),
	}
	if strings.HasPrefix(attachment.Type, "text/") {
		rest, err := io.ReadAll(io.LimitReader(file, maxDraftAttachmentBytes))
		if err != nil {
			return localAttachment{}, fmt.Errorf("read attachment %s: %w", path, err)
		}
		if utf8.Valid(append(head, rest...)) {
			attachment.Charset = "utf-8"
		}
	}
	return attachment, nil
}

// Common types are listed explicitly so detection does not depend on the
// host's mime.types files.
var attachmentTypesByExtension = map[string]string{
	".7z":      "application/x-7z-compressed",
	".csv":     "text/csv",
	".doc":     "application/msword",
	".docx":    "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".eml":     "message/rfc822",
	".gif":     "image/gif",
	".gz":      "application/gzip",
	".heic":    "image/heic",
	".htm":     "text/html",
	".html":    "text/html",
	".ics":     "text/calendar",
	".jpeg":    "image/jpeg",
	".jpg":     "image/jpeg",
	".json":    "application/json",
	".key":     "application/vnd.apple.keynote",
	".md":      "text/markdown",
	".mov":     "video/quicktime",
	".mp3":     "audio/mpeg",
	".mp4":     "video/mp4",
	".numbers": "application/vnd.apple.numbers",
	".odp":     "application/vnd.oasis.opendocument.presentation",
	".ods":     "application/vnd.oasis.opendocument.spreadsheet",
	".odt":     "application/vnd.oasis.opendocument.text",
	".pages":   "application/vnd.apple.pages",
	".pdf":     "application/pdf",
	".png":     "image/png",
	".ppt":     "application/vnd.ms-powerpoint",
	".pptx":    "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	".rtf":     "application/rtf",
	".svg":     "image/svg+xml",
	".tar":     "application/x-tar",
	".tgz":     "application/gzip",
	".tif":     "image/tiff",
	".tiff":    "image/tiff",
	".txt":     "text/plain",
	".vcf":     "text/vcard",
	".webp":    "image/webp",
	".xls":     "application/vnd.ms-excel",
	".xlsx":    "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".xml":     "application/xml",
	".zip":     "application/zip",
}

func detectAttachmentType(name string, head []byte) string {
	extension := strings.ToLower(filepath.Ext(name))
	if known, ok := attachmentTypesByExtension[extension]; ok {
		return known
	}
	if extension != "" {
		if byExtension := mediaTypeOnly(mime.TypeByExtension(extension)); byExtension != "" {
			return byExtension
		}
	}
	if len(head) == 0 {
		return "application/octet-stream"
	}
	if sniffed := mediaTypeOnly(http.DetectContentType(head)); sniffed != "" {
		return sniffed
	}
	return "application/octet-stream"
}

func mediaTypeOnly(value string) string {
	if value == "" {
		return ""
	}
	mediaType, _, err := mime.ParseMediaType(value)
	if err != nil {
		return ""
	}
	return mediaType
}

func formatBytes(size int64) string {
	const mebibyte = 1024 * 1024
	if size >= mebibyte {
		return fmt.Sprintf("%.1f MiB", float64(size)/mebibyte)
	}
	if size >= 1024 {
		return fmt.Sprintf("%.1f KiB", float64(size)/1024)
	}
	return fmt.Sprintf("%d bytes", size)
}

func (c *jmapClient) uploadAttachments(ctx context.Context, files []localAttachment) ([]draftAttachment, error) {
	result := make([]draftAttachment, 0, len(files))
	for _, file := range files {
		uploaded, err := c.uploadAttachment(ctx, file)
		if err != nil {
			return nil, err
		}
		result = append(result, uploaded)
	}
	return result, nil
}

func (c *jmapClient) uploadAttachment(ctx context.Context, file localAttachment) (draftAttachment, error) {
	session, err := c.getSession(ctx)
	if err != nil {
		return draftAttachment{}, err
	}
	if session.UploadURL == "" {
		return draftAttachment{}, fmt.Errorf("Fastmail JMAP session has no upload endpoint")
	}
	accountID := session.PrimaryAccounts[mailCapability]
	uploadURL := strings.ReplaceAll(session.UploadURL, "{accountId}", url.PathEscape(accountID))
	if err := c.validateFastmailURL(uploadURL); err != nil {
		return draftAttachment{}, fmt.Errorf("reject upload URL: %w", err)
	}

	reader, err := os.Open(file.Path)
	if err != nil {
		return draftAttachment{}, fmt.Errorf("attachment: %w", err)
	}
	defer reader.Close()
	info, err := reader.Stat()
	if err != nil {
		return draftAttachment{}, fmt.Errorf("attachment: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() != file.Size {
		return draftAttachment{}, fmt.Errorf("attachment %s changed after it was checked", file.Path)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, io.LimitReader(reader, file.Size))
	if err != nil {
		return draftAttachment{}, fmt.Errorf("create upload request: %w", err)
	}
	req.ContentLength = file.Size
	c.authorize(req)
	req.Header.Set("Content-Type", file.Type)
	uploader := *c.httpClient
	uploader.Timeout = uploadTimeout
	resp, err := uploader.Do(req)
	if err != nil {
		return draftAttachment{}, fmt.Errorf("upload attachment %s: %w", file.Name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return draftAttachment{}, httpStatusError("upload attachment "+file.Name, resp)
	}
	var uploaded uploadResponse
	if err := decodeLimitedJSON(resp.Body, &uploaded); err != nil {
		return draftAttachment{}, fmt.Errorf("decode upload response: %w", err)
	}
	if uploaded.BlobID == "" {
		return draftAttachment{}, fmt.Errorf("Fastmail upload response did not contain a blob ID")
	}
	if uploaded.Size != file.Size {
		return draftAttachment{}, fmt.Errorf(
			"Fastmail stored %d bytes for attachment %s, expected %d",
			uploaded.Size, file.Name, file.Size,
		)
	}
	return draftAttachment{
		BlobID:      uploaded.BlobID,
		Name:        file.Name,
		Type:        file.Type,
		Charset:     file.Charset,
		Disposition: "attachment",
		Size:        file.Size,
	}, nil
}

func (part draftAttachment) bodyPart() map[string]any {
	disposition := part.Disposition
	if disposition == "" {
		disposition = "attachment"
	}
	result := map[string]any{
		"blobId":      part.BlobID,
		"type":        part.Type,
		"disposition": disposition,
	}
	if part.Name != "" {
		result["name"] = part.Name
	}
	if part.Charset != "" {
		result["charset"] = part.Charset
	}
	if part.CID != "" {
		result["cid"] = part.CID
	}
	return result
}

func draftAttachmentFromPart(part jmapPart) draftAttachment {
	return draftAttachment{
		BlobID:      part.BlobID,
		Name:        part.Name,
		Type:        part.Type,
		Charset:     part.Charset,
		Disposition: part.Disposition,
		CID:         part.CID,
		Size:        part.Size,
	}
}

func attachmentsOutput(parts []draftAttachment) []attachment {
	if len(parts) == 0 {
		return nil
	}
	result := make([]attachment, 0, len(parts))
	for _, part := range parts {
		result = append(result, attachment{ID: part.BlobID, Name: part.Name, Type: part.Type, Size: part.Size})
	}
	return result
}

// selectRemovedAttachments resolves --remove-attachment selectors against the
// draft's attachments. A selector is an attachment blob ID or exact filename
// (case-insensitive). It returns the indexes of the parts to remove.
func selectRemovedAttachments(parts []jmapPart, selectors []string) (map[int]bool, error) {
	removed := make(map[int]bool, len(selectors))
	for _, selector := range selectors {
		selector = strings.TrimSpace(selector)
		matches := []int{}
		for index, part := range parts {
			if part.BlobID != "" && part.BlobID == selector {
				matches = append(matches, index)
			}
		}
		if len(matches) == 0 {
			for index, part := range parts {
				if part.Name != "" && strings.EqualFold(part.Name, selector) {
					matches = append(matches, index)
				}
			}
		}
		switch {
		case len(matches) == 0:
			return nil, fmt.Errorf("draft has no attachment %q (attachments: %s)", selector, describeAttachments(parts))
		case len(matches) > 1:
			return nil, fmt.Errorf("attachment name %q matches %d attachments; use the attachment id instead", selector, len(matches))
		}
		removed[matches[0]] = true
	}
	return removed, nil
}

func describeAttachments(parts []jmapPart) string {
	if len(parts) == 0 {
		return "none"
	}
	labels := make([]string, 0, len(parts))
	for _, part := range parts {
		name := part.Name
		if name == "" {
			name = "(unnamed)"
		}
		labels = append(labels, fmt.Sprintf("%s id=%s", name, part.BlobID))
	}
	return strings.Join(labels, ", ")
}

// removeBodyParts deletes leaf parts whose partId is in partIDs and prunes
// multiparts that become empty. It reports whether part should be kept.
func removeBodyParts(part map[string]any, partIDs map[string]bool) bool {
	if part == nil {
		return false
	}
	rawSubParts, isMultipart := part["subParts"].([]any)
	if !isMultipart {
		partID, _ := part["partId"].(string)
		return partID == "" || !partIDs[partID]
	}
	kept := make([]any, 0, len(rawSubParts))
	for _, raw := range rawSubParts {
		child, _ := raw.(map[string]any)
		if removeBodyParts(child, partIDs) {
			kept = append(kept, child)
		}
	}
	part["subParts"] = kept
	return len(kept) > 0
}
