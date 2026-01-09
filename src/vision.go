package main

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// MediaFile represents a temporary file created from base64 data (image or document)
type MediaFile struct {
	Path      string
	MediaType string
	FileType  string // "image" or "document"
}

// VisionContext holds temporary media files (images/documents) for a request
type VisionContext struct {
	Files   []MediaFile
	TempDir string
	mu      sync.Mutex
}

// NewVisionContext creates a new vision context for handling images
func NewVisionContext() *VisionContext {
	return &VisionContext{}
}

// ProcessMessages extracts images and documents from messages and returns modified content
// Media files are saved to temp files and replaced with instructions to read them
func (vc *VisionContext) ProcessMessages(messages []Message) ([]Message, error) {
	var hasMedia bool

	// First pass: check if any images or documents exist
	for _, msg := range messages {
		if containsMedia(msg.Content) {
			hasMedia = true
			break
		}
	}

	if !hasMedia {
		return messages, nil
	}

	// Create temp directory for media files
	tempDir, err := os.MkdirTemp("", "ccbridge-media-*")
	if err != nil {
		return nil, fmt.Errorf("failed to create temp directory: %w", err)
	}
	vc.TempDir = tempDir

	// Process each message
	processed := make([]Message, len(messages))
	for i, msg := range messages {
		newContent, err := vc.processContent(msg.Content)
		if err != nil {
			return nil, err
		}
		processed[i] = Message{
			Role:    msg.Role,
			Content: newContent,
		}
	}

	return processed, nil
}

// processContent handles the content field which can be string or []interface{}
func (vc *VisionContext) processContent(content interface{}) (interface{}, error) {
	switch v := content.(type) {
	case string:
		return v, nil
	case []interface{}:
		return vc.processContentBlocks(v)
	default:
		return content, nil
	}
}

// processContentBlocks processes an array of content blocks
func (vc *VisionContext) processContentBlocks(blocks []interface{}) (string, error) {
	var textParts []string
	var imagePaths []string
	var docPaths []string

	for _, item := range blocks {
		block, ok := item.(map[string]interface{})
		if !ok {
			continue
		}

		blockType, _ := block["type"].(string)

		switch blockType {
		case "text":
			if text, ok := block["text"].(string); ok {
				textParts = append(textParts, text)
			}
		case "image":
			source, ok := block["source"].(map[string]interface{})
			if !ok {
				continue
			}

			sourceType, _ := source["type"].(string)

			switch sourceType {
			case "base64":
				mediaType, _ := source["media_type"].(string)
				data, _ := source["data"].(string)

				if data != "" {
					imgPath, err := vc.saveBase64File(data, mediaType, "image")
					if err != nil {
						return "", fmt.Errorf("failed to save image: %w", err)
					}
					imagePaths = append(imagePaths, imgPath)
				}
			case "url":
				// URL images would need to be downloaded first
				// For now, we'll include the URL in the prompt
				if url, ok := source["url"].(string); ok {
					textParts = append(textParts, fmt.Sprintf("[Image URL: %s]", url))
				}
			}
		case "document":
			source, ok := block["source"].(map[string]interface{})
			if !ok {
				continue
			}

			sourceType, _ := source["type"].(string)

			switch sourceType {
			case "base64":
				mediaType, _ := source["media_type"].(string)
				data, _ := source["data"].(string)

				if data != "" {
					docPath, err := vc.saveBase64File(data, mediaType, "document")
					if err != nil {
						return "", fmt.Errorf("failed to save document: %w", err)
					}
					docPaths = append(docPaths, docPath)
				}
			case "url":
				// URL documents would need to be downloaded first
				if url, ok := source["url"].(string); ok {
					textParts = append(textParts, fmt.Sprintf("[Document URL: %s]", url))
				}
			}
		}
	}

	// Build the final text content
	var result strings.Builder

	// Add any text content first
	if len(textParts) > 0 {
		result.WriteString(strings.Join(textParts, "\n"))
	}

	// Add image references
	if len(imagePaths) > 0 {
		if result.Len() > 0 {
			result.WriteString("\n\n")
		}
		result.WriteString("[The user has attached the following image(s). Use the Read tool to view them:]\n")
		for _, path := range imagePaths {
			result.WriteString(fmt.Sprintf("- %s\n", path))
		}
	}

	// Add document references
	if len(docPaths) > 0 {
		if result.Len() > 0 {
			result.WriteString("\n\n")
		}
		result.WriteString("[The user has attached the following document(s). Use the Read tool to view them:]\n")
		for _, path := range docPaths {
			result.WriteString(fmt.Sprintf("- %s\n", path))
		}
	}

	return result.String(), nil
}

// saveBase64File decodes and saves a base64 file (image or document) to a temp file
func (vc *VisionContext) saveBase64File(data, mediaType, fileType string) (string, error) {
	vc.mu.Lock()
	defer vc.mu.Unlock()

	// Decode base64
	decoded, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return "", fmt.Errorf("failed to decode base64: %w", err)
	}

	// Determine file extension
	ext := getExtensionForMediaType(mediaType)

	// Generate filename based on file type
	var filename string
	if fileType == "document" {
		filename = fmt.Sprintf("document_%d%s", len(vc.Files)+1, ext)
	} else {
		filename = fmt.Sprintf("image_%d%s", len(vc.Files)+1, ext)
	}
	filePath := filepath.Join(vc.TempDir, filename)

	// Write file
	if err := os.WriteFile(filePath, decoded, 0644); err != nil {
		return "", fmt.Errorf("failed to write file: %w", err)
	}

	vc.Files = append(vc.Files, MediaFile{
		Path:      filePath,
		MediaType: mediaType,
		FileType:  fileType,
	})

	return filePath, nil
}

// Cleanup removes all temporary image files
func (vc *VisionContext) Cleanup() {
	if vc.TempDir != "" {
		os.RemoveAll(vc.TempDir)
	}
}

// GetImageDirs returns directories that need to be accessible for image reading
func (vc *VisionContext) GetImageDirs() []string {
	if vc.TempDir != "" {
		return []string{vc.TempDir}
	}
	return nil
}

// HasMedia returns true if any media files (images/documents) were processed
func (vc *VisionContext) HasMedia() bool {
	return len(vc.Files) > 0
}

// HasImages returns true if any images were processed (for backward compatibility)
func (vc *VisionContext) HasImages() bool {
	for _, f := range vc.Files {
		if f.FileType == "image" {
			return true
		}
	}
	return false
}

// containsMedia checks if content contains any image or document blocks
func containsMedia(content interface{}) bool {
	blocks, ok := content.([]interface{})
	if !ok {
		return false
	}

	for _, item := range blocks {
		if block, ok := item.(map[string]interface{}); ok {
			blockType := block["type"]
			if blockType == "image" || blockType == "document" {
				return true
			}
		}
	}
	return false
}

// getExtensionForMediaType returns the file extension for a media type
func getExtensionForMediaType(mediaType string) string {
	switch mediaType {
	// Image types
	case "image/png":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	// Document types
	case "application/pdf":
		return ".pdf"
	case "text/plain":
		return ".txt"
	case "text/markdown":
		return ".md"
	case "text/html":
		return ".html"
	case "application/json":
		return ".json"
	default:
		// Check if it's a document or image based on media type prefix
		if strings.HasPrefix(mediaType, "image/") {
			return ".png"
		}
		return ".bin" // generic binary for unknown types
	}
}
