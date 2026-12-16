package services

import (
	"encoding/json"
	"fmt"
	"strings"
)

const previousVolumeFinalOutlineLimit = 24

type previousVolumeFinalOutline struct {
	ChapterNum int
	Title      string
	Content    json.RawMessage
}

func renderPreviousVolumeFinalOutlines(volumeTitle string, outlines []previousVolumeFinalOutline) string {
	if len(outlines) == 0 {
		return ""
	}
	var builder strings.Builder
	builder.WriteString("\n---\n## 【前卷末尾完整事件大纲 - 卷首直接前文】\n")
	builder.WriteString(fmt.Sprintf("以下是《%s》最后%d章的完整事件，不是标题摘要。新卷第一批必须从最后一章的地点、人物、伤势、道具、关系和未决行动继续，不得重演或回退：\n\n", volumeTitle, len(outlines)))
	for _, outline := range outlines {
		builder.WriteString(fmt.Sprintf("**第%d章：%s**\n", outline.ChapterNum, strings.TrimSpace(outline.Title)))
		var content struct {
			Events []string `json:"events"`
		}
		if json.Unmarshal(outline.Content, &content) == nil {
			for _, event := range content.Events {
				if event = strings.TrimSpace(event); event != "" {
					builder.WriteString("  - ")
					builder.WriteString(event)
					builder.WriteString("\n")
				}
			}
		}
		builder.WriteString("\n")
	}
	return builder.String()
}
