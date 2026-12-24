package releasewatch

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	urlPkg "net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tekmora/epitrop/internal/config"
)

const (
	// filteredModelsPerPoll is the number of models one poll of a filtered source reads.
	filteredModelsPerPoll = 100
	// maxFilteredResponseBytes bounds one poll: 100 models with GGUF data, which holds a chat
	// template each, came to 1.9 MB at most on 2026-12-24.
	maxFilteredResponseBytes = 8 * 1024 * 1024
	licenseTagPrefix         = "license:"
	unknownValue             = "unknown"
)

// filteredModelPayload is a model as the list endpoint returns it for the expand fields
// filteredModelsURL names. The license is read from the tags, which hold it without every
// model card's metadata.
type filteredModelPayload struct {
	ID          string    `json:"id"`
	CreatedAt   time.Time `json:"createdAt"`
	PipelineTag string    `json:"pipeline_tag"`
	Tags        []string  `json:"tags"`
	Safetensors *weights  `json:"safetensors"`
	GGUF        *weights  `json:"gguf"`
}

// weights is what Hugging Face read from the model's files of one format.
type weights struct {
	Total int64 `json:"total"`
}

func (w *weights) known() bool { return w != nil && w.Total > 0 }

// parameters returns the parameter count, or 0 when Hugging Face does not state it. A
// repository without safetensors has the count of its GGUF file.
func (m filteredModelPayload) parameters() int64 {
	switch {
	case m.Safetensors.known():
		return m.Safetensors.Total
	case m.GGUF.known():
		return m.GGUF.Total
	}
	return 0
}

// licenses returns the license ids of the model, none when its license is unknown.
func (m filteredModelPayload) licenses() []string {
	var out []string
	for i := 0; i < len(m.Tags); i++ {
		id, ok := strings.CutPrefix(m.Tags[i], licenseTagPrefix)
		if ok && id != "" && !strings.EqualFold(id, unknownValue) {
			out = append(out, id)
		}
	}
	return out
}

// filterTally counts what became of the models of one poll.
type filterTally struct {
	matched, unknown, kind, parameters, license int
}

// admit reports whether the model passes the filters and counts it. A model whose
// parameter count or license is unknown is not excluded for it.
func (t *filterTally) admit(src *config.HuggingFaceSource, m filteredModelPayload) bool {
	switch {
	case src.PipelineTag != "" && m.PipelineTag != src.PipelineTag:
		t.kind++
		return false
	case src.MaxParameters > 0 && m.parameters() > src.MaxParameters:
		t.parameters++
		return false
	case !licenseAllowed(src.Licenses, m.licenses()):
		t.license++
		return false
	}
	t.matched++
	if len(unknownFacts(m)) > 0 {
		t.unknown++
	}
	return true
}

func licenseAllowed(allowed, have []string) bool {
	if len(allowed) == 0 || len(have) == 0 {
		return true
	}
	return slices.ContainsFunc(have, func(id string) bool {
		return slices.ContainsFunc(allowed, func(want string) bool { return strings.EqualFold(id, want) })
	})
}

// unknownFacts names what Hugging Face does not say about the model.
func unknownFacts(m filteredModelPayload) []string {
	var out []string
	if m.parameters() == 0 {
		out = append(out, "parameter count")
	}
	if len(m.licenses()) == 0 {
		out = append(out, "license")
	}
	return out
}

// modelFacts is the text a filed issue carries, so a reader sees what the filter saw.
func modelFacts(m filteredModelPayload) string {
	kind, parameters, license := m.PipelineTag, unknownValue, strings.Join(m.licenses(), ", ")
	if kind == "" {
		kind = unknownValue
	}
	if n := m.parameters(); n > 0 {
		parameters = strconv.FormatInt(n, 10)
		if !m.Safetensors.known() {
			// Hugging Face reads one GGUF file, which can be a small companion of the model.
			parameters += " (one GGUF file)"
		}
	}
	if license == "" {
		license = unknownValue
	}
	return fmt.Sprintf("kind: %s\nparameters: %s\nlicense: %s", kind, parameters, license)
}

func filteredModelsURL(base string, src *config.HuggingFaceSource) string {
	q := urlPkg.Values{
		"sort":      {"createdAt"},
		"direction": {"-1"},
		"limit":     {strconv.Itoa(filteredModelsPerPoll)},
		"expand[]":  {"createdAt", "gguf", "pipeline_tag", "safetensors", "tags"},
	}
	if src.Order == config.HuggingFaceOrderTrending {
		q.Set("sort", "trendingScore")
	}
	if src.Org != "" {
		q.Set("author", src.Org)
	}
	if src.PipelineTag != "" {
		q.Set("pipeline_tag", src.PipelineTag)
	}
	return base + "/api/models?" + q.Encode()
}

func fetchFilteredModels(ctx context.Context, client *Client, src *config.HuggingFaceSource) ([]ReleaseItem, error) {
	name := huggingFaceSourceName(src)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, filteredModelsURL(client.HuggingFaceBaseURL(), src), nil)
	if err != nil {
		return nil, fmt.Errorf("build huggingface models request for %s: %w", name, err)
	}
	status, _, body, err := client.DoRequest(ctx, req, 30*time.Second, maxFilteredResponseBytes)
	if err != nil {
		return nil, fmt.Errorf("fetch huggingface models for %s: %w", name, err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("huggingface models for %s returned HTTP %d", name, status)
	}
	var models []filteredModelPayload
	if err = json.Unmarshal(body, &models); err != nil {
		return nil, fmt.Errorf("parse huggingface models JSON for %s: %w", name, err)
	}
	if models == nil {
		// A JSON null; an empty list is a list without models.
		return nil, fmt.Errorf("huggingface models for %s: the answer is not a list", name)
	}

	var tally filterTally
	items := make([]ReleaseItem, 0, len(models))
	for i := 0; i < len(models); i++ {
		if models[i].ID == "" {
			return nil, fmt.Errorf("huggingface models for %s: entry %d has no id", name, i+1)
		}
		if tally.admit(src, models[i]) {
			items = append(items, filteredModelItem(name, models[i]))
		}
	}
	logFilterTally(client, name, len(models), tally)
	if src.Order == config.HuggingFaceOrderTrending {
		// The service delivers the last item first; the most trending model goes first.
		slices.Reverse(items)
	}
	return items, nil
}

func filteredModelItem(sourceName string, m filteredModelPayload) ReleaseItem {
	return ReleaseItem{
		ID:          "hf:" + m.ID,
		SourceType:  "huggingface",
		SourceName:  sourceName,
		TagOrModel:  m.ID,
		URL:         "https://huggingface.co/" + m.ID,
		Notes:       modelFacts(m),
		Unknown:     unknownFacts(m),
		Filtered:    true,
		PublishedAt: m.CreatedAt,
	}
}

// logFilterTally says what a poll left out and why. Hugging Face answers an organization or
// kind it does not know with an empty list, so "0 listed" is how a typing error shows.
func logFilterTally(client *Client, name string, listed int, t filterTally) {
	end := ""
	if listed >= filteredModelsPerPoll {
		end = "; the list was full, models after it were not checked"
	}
	client.Logf("release-watch: hf:%s: %d listed, %d matched (%d with an unknown parameter count or license); left out: %d other kind, %d too large, %d other license%s\n",
		name, listed, t.matched, t.unknown, t.kind, t.parameters, t.license, end)
}

// huggingFaceSourceName is the organization the source watches, or its kind without one.
func huggingFaceSourceName(src *config.HuggingFaceSource) string {
	if src.Org != "" {
		return src.Org
	}
	return src.PipelineTag
}

// pollInterval is the least time between two polls of the source; 0 polls on every pass.
func pollInterval(src config.ReleaseWatchSource) time.Duration {
	if src.HuggingFace == nil {
		return 0
	}
	return time.Duration(src.HuggingFace.IntervalHours) * time.Hour
}

// pollKey names the source of a route in the poll times. It holds every filter, so a changed
// filter is polled on the next pass.
func pollKey(routeName string, src config.ReleaseWatchSource) (string, error) {
	data, err := json.Marshal(src.HuggingFace)
	if err != nil {
		return "", fmt.Errorf("marshal source of route %s: %w", routeName, err)
	}
	return routeName + " hf:" + string(data), nil
}
