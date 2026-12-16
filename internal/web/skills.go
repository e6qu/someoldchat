package web

import (
	"github.com/sameoldchat/sameoldchat/internal/domain"
	"net/http"
	"net/url"
	"strings"
)

var skillTemplate = mustPage(`{{define "title"}}Skills · SameOldChat{{end}}
{{define "styles"}}` + shellStyle + shellPageStyle + viewStyle + `<style>
.skills-page{width:min(820px,calc(100% - 32px));margin-inline:auto}
.skills-page .v-head,.skill-line{display:flex;align-items:center;gap:12px;flex-wrap:wrap}
.skills-page h1,.skill-line .skill-label{margin-right:auto;min-width:0}
.skills-page .v-head h1{font-size:24px}
.skills-page details{margin-block:12px}
.skills-page summary{cursor:pointer;font-weight:700}
.skills-page .skill-form{display:grid;gap:14px;padding-block:12px}
.skills-page .skill-form label{display:grid;gap:6px;font-weight:600}
.skills-page :is(input,textarea){font:inherit;background:transparent;color:inherit;padding:9px;border:1px solid var(--muted);border-radius:8px;min-width:0}
.skills-page textarea{resize:vertical;min-height:110px}
.skill-form button{justify-self:end}
.skills-page ul{list-style:none;padding:0}
.skill-line{padding:14px 0;border-bottom:1px solid var(--line);overflow-wrap:anywhere}
.skill-label{flex:1 1 200px}
.skill-line p{margin:4px 0 0;color:var(--muted)}
.skills-page :focus-visible{outline:2px solid currentColor;outline-offset:3px}
</style>{{end}}
{{define "scripts"}}` + shellScript + searchSuggestionsScript + `{{end}}
{{define "content"}}{{template "shell-open" .Shell}}
<main class="v-page skills-page">
  <header class="v-head"><h1>Slackbot skills</h1><a class="v-btn" href="/app/apps">Apps</a></header>
  <p>Save instructions as a canvas. People you share it with can add the skill to their library.</p>
  {{if .Notice}}<p role="status">{{.Notice}}</p>{{end}}
  <nav class="v-tabs" aria-label="Skills">
    <a href="/app/skills?filter=library" {{if eq .Filter "library"}}aria-current="page"{{end}}>My library</a>
    <a href="/app/skills?filter=owned" {{if eq .Filter "owned"}}aria-current="page"{{end}}>Created by me</a>
    <a href="/app/skills?filter=accessible" {{if eq .Filter "accessible"}}aria-current="page"{{end}}>All skills</a>
  </nav>
  <details><summary>Create a skill</summary>
    <form class="skill-form" method="post" action="/app/skills">
      <input type="hidden" name="_csrf" value="{{.CSRF}}">
      <label>Name<input name="display_name" maxlength="255" required></label>
      <label>Description<input name="description" maxlength="2000"></label>
      <label>Instructions<textarea name="instructions" required></textarea></label>
      <button class="v-btn primary" type="submit" name="action" value="create">Create skill</button>
    </form>
  </details>
  <ul aria-label="Skills">{{range .Skills}}
    <li class="skill-line">
      <div class="skill-label"><strong><a href="/app/canvases/{{.ID}}">{{.Name}}</a></strong>{{if .Official}} · Official{{end}}
      {{if .Description}}<p>{{.Description}}</p>{{end}}</div>
      <form method="post" action="/app/skills">
        <input type="hidden" name="_csrf" value="{{$.CSRF}}">
        <input type="hidden" name="skill" value="{{.ID}}">
        <input type="hidden" name="filter" value="{{$.Filter}}">
        {{if .Enabled}}<button class="v-btn" name="action" value="library.remove" aria-label="Remove from library · {{.Name}}">Remove from library</button>
        {{else}}<button class="v-btn primary" name="action" value="library.add" aria-label="Add to library · {{.Name}}">Add to library</button>{{end}}
      </form>
    </li>{{else}}<li class="v-empty">No skills here yet. Create one or browse <a href="/app/skills?filter=accessible">all skills</a>.</li>{{end}}
  </ul>
</main>{{template "shell-close" .Shell}}{{end}}`)

func (h Handler) skills(w http.ResponseWriter, r *http.Request) {
	p, csrf, ok := h.developerPrincipal(w, r)
	if !ok {
		return
	}
	q := domain.SkillRequest{Workspace: p.WorkspaceID, Actor: p.UserID, Action: "list", Filter: r.URL.Query().Get("filter")}
	if q.Filter != "accessible" && q.Filter != "owned" {
		q.Filter = "library"
	}
	if r.Method == http.MethodPost {
		f, ok := h.decodeMutation(w, r, "The skill could not be changed.")
		if !ok {
			return
		}
		q.Action = f["action"]
		switch q.Action {
		case "create":
			q.Name = strings.TrimSpace(f["display_name"])
			q.Description = f["description"]
			q.Instructions = f["instructions"]
		case "library.add", "library.remove":
			q.ID = f["skill"]
		default:
			h.writeMutationError(w, r, http.StatusBadRequest, "Unknown action", "Open Skills and try again.")
			return
		}
		_, err := h.Messages.SkillCatalog(r.Context(), q)
		if err != nil {
			h.writeMutationError(w, r, http.StatusBadRequest, "Couldn’t save the skill", "Check the name, instructions and your access to the canvas.")
			return
		}
		target := url.Values{"changed": {q.Action}, "filter": {f["filter"]}}
		http.Redirect(w, r, "/app/skills?"+target.Encode(), http.StatusSeeOther)
		return
	}
	rows, err := h.Messages.SkillCatalog(r.Context(), q)
	if err != nil {
		h.writeStoreError(w, err, "Skills are temporarily unavailable.")
		return
	}
	notice := map[string]string{"create": "Skill created.", "library.add": "Skill added to library.", "library.remove": "Personal selection removed. A skill set or workspace setting can keep this skill enabled."}[r.URL.Query().Get("changed")]
	h.writeHTML(w, skillTemplate, map[string]any{"Shell": h.newShell(r, p, shellRequest{}), "CSRF": csrf, "Filter": q.Filter, "Skills": rows, "Notice": notice}, http.StatusOK, "skills rendering unavailable")
}
