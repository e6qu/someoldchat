package domain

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
