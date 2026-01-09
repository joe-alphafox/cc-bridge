package main

import (
	"encoding/base64"
	"os"
	"strings"
	"testing"
)

func TestContainsMedia(t *testing.T) {
	tests := []struct {
		name    string
		content interface{}
		want    bool
	}{
		{
			name:    "string content",
			content: "Hello",
			want:    false,
		},
		{
			name: "text block only",
			content: []interface{}{
				map[string]interface{}{"type": "text", "text": "Hello"},
			},
			want: false,
		},
		{
			name: "image block",
			content: []interface{}{
				map[string]interface{}{"type": "image", "source": map[string]interface{}{}},
			},
			want: true,
		},
		{
			name: "document block",
			content: []interface{}{
				map[string]interface{}{"type": "document", "source": map[string]interface{}{}},
			},
			want: true,
		},
		{
			name: "mixed blocks with image",
			content: []interface{}{
				map[string]interface{}{"type": "text", "text": "Hello"},
				map[string]interface{}{"type": "image", "source": map[string]interface{}{}},
			},
			want: true,
		},
		{
			name: "mixed blocks with document",
			content: []interface{}{
				map[string]interface{}{"type": "text", "text": "Hello"},
				map[string]interface{}{"type": "document", "source": map[string]interface{}{}},
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := containsMedia(tt.content); got != tt.want {
				t.Errorf("containsMedia() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGetExtensionForMediaType(t *testing.T) {
	tests := []struct {
		mediaType string
		want      string
	}{
		// Image types
		{"image/png", ".png"},
		{"image/jpeg", ".jpg"},
		{"image/jpg", ".jpg"},
		{"image/gif", ".gif"},
		{"image/webp", ".webp"},
		{"image/unknown", ".png"}, // unknown image type defaults to .png

		// Document types
		{"application/pdf", ".pdf"},
		{"text/plain", ".txt"},
		{"text/markdown", ".md"},
		{"text/html", ".html"},
		{"application/json", ".json"},

		// Unknown types
		{"application/unknown", ".bin"},
		{"", ".bin"},
	}

	for _, tt := range tests {
		t.Run(tt.mediaType, func(t *testing.T) {
			if got := getExtensionForMediaType(tt.mediaType); got != tt.want {
				t.Errorf("getExtensionForMediaType(%q) = %q, want %q", tt.mediaType, got, tt.want)
			}
		})
	}
}

func TestVisionContext_SaveBase64File(t *testing.T) {
	vc := NewVisionContext()
	defer vc.Cleanup()

	// Create temp directory
	tempDir, err := os.MkdirTemp("", "test-vision-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tempDir)
	vc.TempDir = tempDir

	tests := []struct {
		name      string
		data      string
		mediaType string
		fileType  string
		wantExt   string
	}{
		{
			name:      "PNG image",
			data:      base64.StdEncoding.EncodeToString([]byte("fake png data")),
			mediaType: "image/png",
			fileType:  "image",
			wantExt:   ".png",
		},
		{
			name:      "PDF document",
			data:      base64.StdEncoding.EncodeToString([]byte("fake pdf data")),
			mediaType: "application/pdf",
			fileType:  "document",
			wantExt:   ".pdf",
		},
		{
			name:      "Text document",
			data:      base64.StdEncoding.EncodeToString([]byte("hello world")),
			mediaType: "text/plain",
			fileType:  "document",
			wantExt:   ".txt",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, err := vc.saveBase64File(tt.data, tt.mediaType, tt.fileType)
			if err != nil {
				t.Fatalf("saveBase64File() error = %v", err)
			}

			// Check extension
			if !strings.HasSuffix(path, tt.wantExt) {
				t.Errorf("path = %q, want suffix %q", path, tt.wantExt)
			}

			// Check file exists
			if _, err := os.Stat(path); os.IsNotExist(err) {
				t.Errorf("file does not exist: %s", path)
			}

			// Check file type prefix
			if tt.fileType == "document" && !strings.Contains(path, "document_") {
				t.Errorf("path = %q, want to contain 'document_'", path)
			}
			if tt.fileType == "image" && !strings.Contains(path, "image_") {
				t.Errorf("path = %q, want to contain 'image_'", path)
			}
		})
	}
}

func TestVisionContext_ProcessMessages_WithDocument(t *testing.T) {
	vc := NewVisionContext()
	defer vc.Cleanup()

	pdfData := base64.StdEncoding.EncodeToString([]byte("fake PDF content"))

	messages := []Message{
		{
			Role: "user",
			Content: []interface{}{
				map[string]interface{}{
					"type": "text",
					"text": "What's in this PDF?",
				},
				map[string]interface{}{
					"type": "document",
					"source": map[string]interface{}{
						"type":       "base64",
						"media_type": "application/pdf",
						"data":       pdfData,
					},
				},
			},
		},
	}

	processed, err := vc.ProcessMessages(messages)
	if err != nil {
		t.Fatalf("ProcessMessages() error = %v", err)
	}

	if len(processed) != 1 {
		t.Fatalf("ProcessMessages() returned %d messages, want 1", len(processed))
	}

	content, ok := processed[0].Content.(string)
	if !ok {
		t.Fatalf("Content is not a string")
	}

	// Should contain the text
	if !strings.Contains(content, "What's in this PDF?") {
		t.Errorf("Content missing text, got: %s", content)
	}

	// Should contain document reference
	if !strings.Contains(content, "document(s)") {
		t.Errorf("Content missing document reference, got: %s", content)
	}

	// Should have a file
	if len(vc.Files) != 1 {
		t.Errorf("Expected 1 file, got %d", len(vc.Files))
	}

	if vc.Files[0].FileType != "document" {
		t.Errorf("File type = %q, want 'document'", vc.Files[0].FileType)
	}

	if vc.Files[0].MediaType != "application/pdf" {
		t.Errorf("Media type = %q, want 'application/pdf'", vc.Files[0].MediaType)
	}
}

func TestVisionContext_HasMedia(t *testing.T) {
	vc := NewVisionContext()

	if vc.HasMedia() {
		t.Error("HasMedia() should be false for empty context")
	}

	vc.Files = append(vc.Files, MediaFile{
		Path:      "/tmp/test.pdf",
		MediaType: "application/pdf",
		FileType:  "document",
	})

	if !vc.HasMedia() {
		t.Error("HasMedia() should be true after adding file")
	}
}

func TestVisionContext_HasImages(t *testing.T) {
	vc := NewVisionContext()

	if vc.HasImages() {
		t.Error("HasImages() should be false for empty context")
	}

	// Add a document (not an image)
	vc.Files = append(vc.Files, MediaFile{
		Path:      "/tmp/test.pdf",
		MediaType: "application/pdf",
		FileType:  "document",
	})

	if vc.HasImages() {
		t.Error("HasImages() should be false when only documents present")
	}

	// Add an image
	vc.Files = append(vc.Files, MediaFile{
		Path:      "/tmp/test.png",
		MediaType: "image/png",
		FileType:  "image",
	})

	if !vc.HasImages() {
		t.Error("HasImages() should be true after adding image")
	}
}
