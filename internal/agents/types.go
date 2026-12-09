package agents

import (
	"github.com/kkdai/linebot-helper-go/internal/gemini"
)

// IntentType represents the type of user intent detected by the Orchestrator.
type IntentType string

const (
	IntentChat             IntentType = "chat"
	IntentURLSummary       IntentType = "url_summary"
	IntentYouTubeSummary   IntentType = "youtube"
	IntentImageAnalysis    IntentType = "image"
	IntentLocationSearch   IntentType = "location"
	IntentGitHubSummary    IntentType = "github"
	IntentCommand          IntentType = "command"
	IntentRestaurantSearch IntentType = "restaurant_search"
	IntentUnknown          IntentType = "unknown"
)

// Intent represents a detected user intent.
type Intent struct {
	Type       IntentType
	Confidence float64
	Data       map[string]string
}

// AgentResponse holds the standardized response from any specialist agent or command handler.
type AgentResponse struct {
	Status          string
	Intent          string
	Response        string
	Answer          string
	Content         string
	Summary         string
	Places          string
	Analysis        string
	URL             string
	ContentType     string
	Mode            string
	ErrorMessage    string
	HasHistory      bool
	NeedLocation    bool
	HasLocation     bool
	Latitude        float64
	Longitude       float64
	Address         string
	Sources         []gemini.GroundingSource
	RestaurantNames []string
	Images          [][]byte
}

// OrchestratorResult holds the aggregated result from Orchestrator processing.
type OrchestratorResult struct {
	Success   bool
	Responses []AgentResponse
	Intents   []Intent
	Error     string
}
