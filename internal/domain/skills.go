package domain

import (
	"slices"
	"strings"
	"unicode/utf8"
)

const SkillSetLimit = 25

func ValidSkillCategory(category string) bool {
	switch category {
	case "", "communication", "customer_support", "data_and_analytics", "engineering", "product_management", "productivity", "professional_development", "project_management", "sales", "system", "team_management", "other":
		return true
	}
	return false
}

// MetadataError validates only supplied fields on partial updates.
func (q SkillRequest) MetadataError() string {
	name := strings.TrimSpace(q.Name)
	if name == "" && (q.Action == "create" || slices.Contains(q.Fields, "display_name")) {
		if q.Set {
			return "display_name_required"
		}
		return "invalid_arguments"
	}
	if utf8.RuneCountInString(name) > 255 {
		return "display_name_too_long"
	}
	limit := 400
	if q.Set {
		limit = 2000
	}
	if utf8.RuneCountInString(q.Description) > limit {
		return "description_too_long"
	}
	if utf8.RuneCountInString(q.Prompt) > 200 {
		return "example_prompt_too_long"
	}
	if !ValidSkillCategory(q.Category) {
		return "invalid_category"
	}
	if len(q.Instructions) > 500000 {
		return "instructions_too_large"
	}
	return ""
}

// Skill stores catalog metadata. Instructions are read from the canvas under
// the requesting member's grants and are never cached in the catalog.
type Skill struct {
	ID                                  string
	Owner                               UserID
	Set                                 bool
	Name, Description, Category, Prompt string
	Instructions                        string `json:"-"`
	Items                               []string
	Official                            bool
	AutoEnable                          string
	Groups                              []string
	Created, Updated, Version           int64
	Library                             []UserID
	Enabled, InheritedOnly              bool `json:"-"`
}

type SkillRequest struct {
	Workspace                                             WorkspaceID
	Actor                                                 UserID
	Action                                                string
	Set                                                   bool
	ID, Name, Description, Category, Prompt, Instructions string
	Items                                                 []string
	AutoEnable                                            string
	Groups                                                []string
	Filter                                                string
	Fields                                                []string
}
