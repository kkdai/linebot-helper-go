package agents

import (
	"context"
	"iter"

	"github.com/kkdai/linebot-helper-go/internal/config"
	"github.com/kkdai/linebot-helper-go/internal/gemini"
	"google.golang.org/adk/model"
	adkgemini "google.golang.org/adk/model/gemini"
	"google.golang.org/genai"
)

// ADKVersion records the Google ADK for Go version used by this package.
const ADKVersion = "v1.9.0"

// adkModelAdapter adapts *gemini.Client to google.golang.org/adk/model.LLM.
type adkModelAdapter struct {
	modelName string
	client    *gemini.Client
}

func (m *adkModelAdapter) Name() string {
	return m.modelName
}

func (m *adkModelAdapter) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		var contents []gemini.Content
		for _, c := range req.Contents {
			if c == nil {
				continue
			}
			var parts []gemini.Part
			for _, p := range c.Parts {
				if p != nil && p.Text != "" {
					parts = append(parts, gemini.NewTextPart(p.Text))
				}
			}
			contents = append(contents, gemini.Content{
				Role:  c.Role,
				Parts: parts,
			})
		}
		res, err := m.client.GenerateContent(ctx, gemini.GenerateOptions{
			Model:    m.modelName,
			Contents: contents,
		})
		if err != nil {
			yield(nil, err)
			return
		}
		yield(&model.LLMResponse{
			Content: &genai.Content{
				Role:  "model",
				Parts: []*genai.Part{{Text: res.Text}},
			},
			TurnComplete: true,
		}, nil)
	}
}

func newADKModel(cfg *config.Config, client *gemini.Client, modelName string) model.LLM {
	if modelName == "" {
		modelName = "gemini-3.1-flash-lite"
	}
	if cfg != nil && cfg.GoogleCloudProject != "" {
		loc := cfg.GoogleCloudLocation
		if loc == "" {
			loc = "global"
		}
		if llm, err := adkgemini.NewModel(context.Background(), modelName, &genai.ClientConfig{
			Backend:  genai.BackendVertexAI,
			Project:  cfg.GoogleCloudProject,
			Location: loc,
		}); err == nil {
			return llm
		}
	}
	return &adkModelAdapter{modelName: modelName, client: client}
}
