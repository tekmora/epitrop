package config

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

const (
	// HuggingFaceOrderNewest lists the models created last first.
	HuggingFaceOrderNewest = "newest"
	// HuggingFaceOrderTrending lists the models trending most first.
	HuggingFaceOrderTrending = "trending"
	MaxHuggingFaceLicenses   = 32
	// MaxHuggingFaceIntervalHours is one year.
	MaxHuggingFaceIntervalHours = 8760
	// MaxHuggingFaceParameters is the largest integer JSON readers keep exact, 2^53-1.
	MaxHuggingFaceParameters = 1<<53 - 1
	maxHuggingFaceNameLength = 128
)

var (
	hfPipelineTagPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	hfLicensePattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)
)

// HuggingFaceSource watches the models of a kind, of an organization, or both, and passes
// on those within its limits. A zero limit is not applied.
type HuggingFaceSource struct {
	Org         string `koanf:"org" json:"org,omitempty"`
	PipelineTag string `koanf:"pipeline_tag" json:"pipeline_tag,omitempty"`
	Order       string `koanf:"order" json:"order,omitempty"`
	// MaxParameters is the highest parameter count that passes.
	MaxParameters int64 `koanf:"max_parameters" json:"max_parameters,omitempty"`
	// Licenses are the license ids that pass, compared without regard to case.
	Licenses []string `koanf:"licenses" json:"licenses,omitempty"`
	// IntervalHours is the least time between two polls; 0 polls on every pass.
	IntervalHours int `koanf:"interval_hours" json:"interval_hours,omitempty"`
}

func applyHuggingFaceDefaults(sources []ReleaseWatchSource) {
	for i := 0; i < len(sources); i++ {
		if hf := sources[i].HuggingFace; hf != nil && hf.Order == "" {
			hf.Order = HuggingFaceOrderNewest
		}
	}
}

func validateHuggingFaceSource(hf *HuggingFaceSource) error {
	if err := validateHuggingFaceNames(hf); err != nil {
		return err
	}
	if hf.Order != HuggingFaceOrderNewest && hf.Order != HuggingFaceOrderTrending {
		return fmt.Errorf("order must be %s or %s: %q", HuggingFaceOrderNewest, HuggingFaceOrderTrending, hf.Order)
	}
	if hf.MaxParameters < 0 || hf.MaxParameters > MaxHuggingFaceParameters {
		return fmt.Errorf("max_parameters must be 0..%d", int64(MaxHuggingFaceParameters))
	}
	if hf.IntervalHours < 0 || hf.IntervalHours > MaxHuggingFaceIntervalHours {
		return fmt.Errorf("interval_hours must be 0..%d", MaxHuggingFaceIntervalHours)
	}
	return validateHuggingFaceLicenses(hf.Licenses)
}

func validateHuggingFaceNames(hf *HuggingFaceSource) error {
	if hf.Org == "" && hf.PipelineTag == "" {
		return errors.New("must specify org, pipeline_tag or both")
	}
	if hf.Org != "" && !validHuggingFaceOrg(hf.Org) {
		return fmt.Errorf("invalid org %q", hf.Org)
	}
	if hf.PipelineTag != "" && !validHuggingFaceName(hfPipelineTagPattern, hf.PipelineTag) {
		return fmt.Errorf("invalid pipeline_tag %q", hf.PipelineTag)
	}
	return nil
}

func validateHuggingFaceLicenses(licenses []string) error {
	if len(licenses) > MaxHuggingFaceLicenses {
		return fmt.Errorf("licenses: exceeds %d", MaxHuggingFaceLicenses)
	}
	for i := 0; i < len(licenses); i++ {
		if !validHuggingFaceName(hfLicensePattern, licenses[i]) {
			return fmt.Errorf("licenses/%d: invalid license id %q", i, licenses[i])
		}
		// A model whose license is unknown always passes, so listing it would change nothing.
		if strings.EqualFold(licenses[i], "unknown") {
			return fmt.Errorf("licenses/%d: a model with an unknown license is always reported; remove %q", i, licenses[i])
		}
	}
	return nil
}

func validHuggingFaceOrg(org string) bool {
	return hfOrgPattern.MatchString(org) && !isDotSegment(org)
}

func validHuggingFaceName(pattern *regexp.Regexp, name string) bool {
	return len(name) <= maxHuggingFaceNameLength && pattern.MatchString(name)
}
