package handlers

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

func truncateFanqieError(message string, limit int) string {
	// Sidecar/browser failures can reflect a Cookie, a request body, or a page
	// snapshot. Reuse the provider diagnostic scrubber before this text reaches
	// a durable upload row or the project API.
	message = strings.TrimSpace(string(redactProviderDiagnosticBody([]byte(message))))
	runes := []rune(message)
	if limit > 0 && len(runes) > limit {
		return string(runes[:limit])
	}
	return message
}

type fanqieBatchUploadResult struct {
	status          string
	errorMessage    string
	fanqieChapterID string
}

type fanqieBatchWireResult struct {
	ChapterID       string          `json:"chapter_id"`
	Status          string          `json:"status"`
	Error           json.RawMessage `json:"error"`
	FanqieChapterID string          `json:"fanqie_chapter_id"`
	Title           string          `json:"title,omitempty"`
	Screenshot      string          `json:"screenshot,omitempty"`
	Message         string          `json:"message,omitempty"`
	CurrentURL      string          `json:"current_url,omitempty"`
}

type fanqieBatchAPIResult struct {
	ChapterID       string `json:"chapter_id"`
	Status          string `json:"status"`
	Error           string `json:"error,omitempty"`
	FanqieChapterID string `json:"fanqie_chapter_id,omitempty"`
	Title           string `json:"title,omitempty"`
	Screenshot      string `json:"screenshot,omitempty"`
	Message         string `json:"message,omitempty"`
	CurrentURL      string `json:"current_url,omitempty"`
}

type fanqieBatchAPIResponse struct {
	Status    string                 `json:"status"`
	Total     int                    `json:"total"`
	Success   int                    `json:"success"`
	Failed    int                    `json:"failed"`
	Uncertain int                    `json:"uncertain"`
	Results   []fanqieBatchAPIResult `json:"results"`
}

func normalizeFanqieBatchResponse(
	raw []byte,
	chapterIDs []string,
) (fanqieBatchAPIResponse, map[string]fanqieBatchUploadResult, error) {
	var wire struct {
		Results []fanqieBatchWireResult `json:"results"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fanqieBatchAPIResponse{}, nil, fmt.Errorf("decode batch upload response: %w", err)
	}
	if len(wire.Results) != len(chapterIDs) {
		return fanqieBatchAPIResponse{}, nil, fmt.Errorf(
			"batch upload returned %d results for %d chapters", len(wire.Results), len(chapterIDs))
	}

	expected := make(map[string]struct{}, len(chapterIDs))
	for _, chapterID := range chapterIDs {
		expected[chapterID] = struct{}{}
	}
	apiByID := make(map[string]fanqieBatchAPIResult, len(chapterIDs))
	resultByID := make(map[string]fanqieBatchUploadResult, len(chapterIDs))
	for _, wireResult := range wire.Results {
		parsedID, err := uuid.Parse(strings.TrimSpace(wireResult.ChapterID))
		if err != nil {
			return fanqieBatchAPIResponse{}, nil, fmt.Errorf("batch upload returned invalid chapter id")
		}
		chapterID := parsedID.String()
		status := strings.TrimSpace(wireResult.Status)
		if _, ok := expected[chapterID]; !ok || !validFanqieUploadStatus(status) {
			return fanqieBatchAPIResponse{}, nil, fmt.Errorf("batch upload returned an unknown chapter or invalid status")
		}
		if _, duplicate := resultByID[chapterID]; duplicate {
			return fanqieBatchAPIResponse{}, nil, fmt.Errorf("batch upload returned a duplicate chapter")
		}

		errorMessage, err := fanqieWireErrorMessage(wireResult.Error)
		if err != nil {
			return fanqieBatchAPIResponse{}, nil, fmt.Errorf("decode upload error for chapter %s: %w", chapterID, err)
		}
		remoteID := strings.TrimSpace(wireResult.FanqieChapterID)
		if len(remoteID) > 200 {
			status = "uncertain"
			remoteID = ""
			errorMessage = "上传服务返回的远端章节标识无效"
		}
		if status == "success" && remoteID == "" {
			status = "uncertain"
			errorMessage = "上传服务报告成功但未返回远端章节标识"
		}
		if status == "failed" && strings.TrimSpace(errorMessage) == "" {
			errorMessage = "上传服务明确报告失败"
		}
		if status == "uncertain" && strings.TrimSpace(errorMessage) == "" {
			errorMessage = "上传服务无法确认远端发布结果"
		}
		errorMessage = truncateFanqieError(errorMessage, 4_000)

		apiResult := fanqieBatchAPIResult{
			ChapterID:       chapterID,
			Status:          status,
			Error:           errorMessage,
			FanqieChapterID: remoteID,
			Title:           wireResult.Title,
			Screenshot:      wireResult.Screenshot,
			Message:         wireResult.Message,
			CurrentURL:      wireResult.CurrentURL,
		}
		apiByID[chapterID] = apiResult
		resultByID[chapterID] = fanqieBatchUploadResult{
			status: status, errorMessage: errorMessage, fanqieChapterID: remoteID,
		}
	}

	response := fanqieBatchAPIResponse{
		Status:  "success",
		Total:   len(chapterIDs),
		Results: make([]fanqieBatchAPIResult, 0, len(chapterIDs)),
	}
	for _, chapterID := range chapterIDs {
		apiResult, ok := apiByID[chapterID]
		if !ok {
			return fanqieBatchAPIResponse{}, nil, fmt.Errorf("batch upload omitted chapter %s", chapterID)
		}
		response.Results = append(response.Results, apiResult)
		switch apiResult.Status {
		case "success":
			response.Success++
		case "failed":
			response.Failed++
		case "uncertain":
			response.Uncertain++
		}
	}
	if response.Uncertain > 0 {
		response.Status = "uncertain"
	} else if response.Failed > 0 {
		response.Status = "failed"
	}
	return response, resultByID, nil
}

func fanqieWireErrorMessage(raw json.RawMessage) (string, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "", nil
	}
	var message string
	if err := json.Unmarshal(raw, &message); err == nil {
		return strings.TrimSpace(message), nil
	}
	var value interface{}
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", err
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}
