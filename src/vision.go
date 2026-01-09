package main

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// ImageFile represents a temporary image file created from base64 data
type ImageFile struct {
	Path      string
	MediaType string
}

// VisionContext holds temporary image files for a request
type VisionContext struct {
	Images  []ImageFile
	TempDir string
	mu      sync.Mutex
}

// NewVisionContext creates a new vision context for handling images
func NewVisionContext() *VisionContext {
	return &VisionContext{}
}

// ProcessMessages extracts images from messages and returns modified content
// Images are saved to temp files and replaced with instructions to read them
func (vc *VisionContext) ProcessMessages(messages []Message) ([]Message, error) {
	var hasImages bool

	// First pass: check if any images exist
	for _, msg := range messages {
		if containsImages(msg.Content) {
			hasImages = true
			break
		}
	}

	if !hasImages {
		return messages, nil
	}

	// Create temp directory for images
	tempDir, err := os.MkdirTemp("", "ccbridge-images-*")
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
					imgPath, err := vc.saveBase64Image(data, mediaType)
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

	return result.String(), nil
}

// saveBase64Image decodes and saves a base64 image to a temp file
func (vc *VisionContext) saveBase64Image(data, mediaType string) (string, error) {
	vc.mu.Lock()
	defer vc.mu.Unlock()

	// Decode base64
	decoded, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return "", fmt.Errorf("failed to decode base64: %w", err)
	}

	// Determine file extension
	ext := getExtensionForMediaType(mediaType)

	// Generate filename
	filename := fmt.Sprintf("image_%d%s", len(vc.Images)+1, ext)
	filePath := filepath.Join(vc.TempDir, filename)

	// Write file
	if err := os.WriteFile(filePath, decoded, 0644); err != nil {
		return "", fmt.Errorf("failed to write image file: %w", err)
	}

	vc.Images = append(vc.Images, ImageFile{
		Path:      filePath,
		MediaType: mediaType,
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

// HasImages returns true if any images were processed
func (vc *VisionContext) HasImages() bool {
	return len(vc.Images) > 0
}

// containsImages checks if content contains any image blocks
func containsImages(content interface{}) bool {
	blocks, ok := content.([]interface{})
	if !ok {
		return false
	}

	for _, item := range blocks {
		if block, ok := item.(map[string]interface{}); ok {
			if block["type"] == "image" {
				return true
			}
		}
	}
	return false
}

// getExtensionForMediaType returns the file extension for a media type
func getExtensionForMediaType(mediaType string) string {
	switch mediaType {
	case "image/png":
		return ".png"
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	default:
		return ".png" // default to png
	}
}
