package domain

import (
	"errors"
	"path"
	"strings"
)

const MaxAttachmentSize = 20 << 20

var (
	ErrAttachmentPosition = errors.New("invalid page or offset for this attachment type")
	ErrAttachmentMissing  = errors.New("attachment not found on this message")
	ErrAttachmentSize     = errors.New("attachment exceeds the 20 MiB file limit or encoded transfer limit")
	ErrAttachmentEncoding = errors.New("invalid or unsupported attachment encoding")
	ErrAttachmentFormat   = errors.New("unsupported attachment format")
	ErrAttachmentView     = errors.New("image view requires a PDF, PNG or JPEG; PNG and JPEG require view=image")
	ErrAttachmentSheet    = errors.New("sheet is only valid for XLSX")
)

type AttachmentRequest struct {
	Account      string `json:"account"`
	Folder       string `json:"folder" jsonschema:"Exact folder from mail_get"`
	UID          uint32 `json:"uid"`
	UIDValidity  uint32 `json:"uid_validity" jsonschema:"Required UIDVALIDITY from mail_get"`
	AttachmentID string `json:"attachment_id" jsonschema:"Exact attachment_id from mail_get with include_attachments=true"`
	Page         int    `json:"page,omitempty" jsonschema:"1-based PDF page, PPTX slide or text page; default 1"`
	Offset       int    `json:"offset,omitempty" jsonschema:"Only pass a next_offset returned for a long PDF page or PPTX slide"`
	Sheet        string `json:"sheet,omitempty" jsonschema:"Exact XLSX sheet name; defaults to first sheet"`
	View         string `json:"view,omitempty" jsonschema:"text (default), or image for a PDF page, PNG or JPEG"`
}

// AttachmentFile stays inside the service. Only a selected page may reach MCP.
type AttachmentFile struct {
	Attachment
	Format  string
	Charset string
	Data    []byte `json:"-"`
}

// FormatFor rejects unsupported combinations before any file bytes are fetched.
// A filename is a hint for generic MIME types, never a filesystem path.
func (a Attachment) FormatFor(q AttachmentRequest) (string, error) {
	var format string
	switch a.ContentType {
	case "application/pdf", "application/x-pdf":
		format = "pdf"
	case "application/vnd.openxmlformats-officedocument.wordprocessingml.document":
		format = "docx"
	case "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":
		format = "xlsx"
	case "application/vnd.openxmlformats-officedocument.presentationml.presentation":
		format = "pptx"
	case "text/plain", "text/csv", "application/csv", "text/markdown", "text/x-markdown", "text/tab-separated-values", "application/json", "text/json":
		format = "text"
	case "application/vnd.ms-excel":
		if strings.EqualFold(path.Ext(a.Filename), ".csv") {
			format = "text"
		}
	case "image/png", "image/jpeg":
		format = "image"
	case "application/octet-stream", "application/zip":
		switch ext := strings.ToLower(path.Ext(a.Filename)); ext {
		case ".docx", ".xlsx", ".pptx", ".pdf":
			format = ext[1:]
		case ".txt", ".md", ".csv", ".tsv", ".json":
			format = "text"
		case ".png", ".jpg", ".jpeg":
			format = "image"
		}
	}
	if format == "" {
		return "", ErrAttachmentFormat
	}
	if (q.View == "image" && format != "image" && format != "pdf") || (format == "image" && q.View != "image") {
		return "", ErrAttachmentView
	}
	if q.Sheet != "" && format != "xlsx" {
		return "", ErrAttachmentSheet
	}
	if (q.Offset != 0 && format != "pptx" && format != "pdf") || (format == "image" && q.Page > 1) {
		return "", ErrAttachmentPosition
	}
	return format, nil
}
