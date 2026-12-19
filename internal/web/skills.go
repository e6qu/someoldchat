package web

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/sameoldchat/sameoldchat/internal/domain"
	"github.com/sameoldchat/sameoldchat/internal/store"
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
.skills-page :is(input,textarea,select){font:inherit;background:transparent;color:inherit;padding:9px;border:1px solid var(--muted);border-radius:8px;min-width:0}
.skills-page .set-editor{padding:10px 0;border-bottom:1px solid var(--line);overflow-wrap:anywhere}
.set-editor select{max-width:100%}
.set-editor .skill-line{border-bottom:0}
.skills-page .v-tabs{display:flex;flex-wrap:wrap}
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
    <a href="/app/skills?filter=sets" {{if eq .Filter "sets"}}aria-current="page"{{end}}>Skill sets</a>
  </nav>
  {{if eq .Filter "sets"}}
  <p>Group skills into private sets. Adding a set to your library enables its skills while you have access to their canvases.</p>
  <details><summary>Create a skill set</summary>
    <form class="skill-form" method="post" action="/app/skills">
      <input type="hidden" name="_csrf" value="{{.CSRF}}">
      <label>Set name<input name="display_name" maxlength="255" required></label>
      <button class="v-btn primary" name="action" value="set.create">Create set</button>
    </form>
  </details>
  <ul aria-label="Skill sets">{{range $set := .Sets}}
    <li class="set-editor" id="{{.ID}}">
      <div class="skill-line">
        <strong class="skill-label">{{.Name}}</strong>
        <form method="post" action="/app/skills">
          <input type="hidden" name="_csrf" value="{{$.CSRF}}">
          <input type="hidden" name="skill" value="{{.ID}}">
          {{if .Enabled}}<button class="v-btn" name="action" value="set.library.remove" aria-label="Disable set · {{.Name}}">Disable set</button>
          {{else}}<button class="v-btn" name="action" value="set.library.add" aria-label="Enable set · {{.Name}}">Enable set</button>{{end}}
        </form>
      </div>
      {{range .Included}}
      <form class="skill-line" method="post" action="/app/skills">
        <input type="hidden" name="_csrf" value="{{$.CSRF}}">
        <input type="hidden" name="skill" value="{{$set.ID}}">
        <input type="hidden" name="item" value="{{.ID}}">
        {{if .Name}}<a class="skill-label" href="/app/canvases/{{.ID}}">{{.Name}}</a>{{else}}<span class="skill-label">Unavailable skill</span>{{end}}
        <button class="v-btn" name="action" value="set.items.remove" aria-label="Remove from set · {{if .Name}}{{.Name}}{{else}}Unavailable skill {{.ID}}{{end}} · {{$set.Name}}">Remove from set</button>
      </form>
      {{else}}<p>No skills in this set.</p>{{end}}
      {{if ge (len .Included) $.SetLimit}}<p>This set is full. Remove a skill to add another.</p>{{else if .Available}}
      <form class="skill-line" method="post" action="/app/skills">
        <input type="hidden" name="_csrf" value="{{$.CSRF}}">
        <input type="hidden" name="skill" value="{{.ID}}">
        <select class="skill-label" name="item" required aria-label="Choose a skill for {{.Name}}">
          <option value="">Choose a skill</option>
          {{range .Available}}<option value="{{.ID}}">{{.Name}}</option>{{end}}
        </select>
        <button class="v-btn" name="action" value="set.items.add" aria-label="Add to set · {{.Name}}">Add to set</button>
      </form>
      {{end}}
      <details><summary>Edit set · {{.Name}}</summary>
        <form class="skill-form" method="post" action="/app/skills">
          <input type="hidden" name="_csrf" value="{{$.CSRF}}">
          <input type="hidden" name="skill" value="{{.ID}}">
          <label>Set name<input name="display_name" maxlength="255" value="{{.Name}}" required></label>
          <button class="v-btn" name="action" value="set.update">Rename set</button>
        </form>
        <form method="post" action="/app/skills">
          <input type="hidden" name="_csrf" value="{{$.CSRF}}">
          <input type="hidden" name="skill" value="{{.ID}}">
          <p>Deleting a set keeps its skills and canvases.</p>
          <button class="v-btn" name="action" value="set.delete" aria-label="Delete set · {{.Name}}">Delete set</button>
        </form>
      </details>
    </li>{{else}}<li class="v-empty">No skill sets yet.</li>{{end}}
  </ul>
  {{else}}
  <details><summary>Create a skill</summary>
    <form class="skill-form" method="post" action="/app/skills">
      <input type="hidden" name="_csrf" value="{{.CSRF}}">
      <label>Name<input name="display_name" maxlength="255" required></label>
      <label>Description<input name="description" maxlength="400"></label>
      <label>Instructions<textarea name="instructions" required></textarea></label>
      <button class="v-btn primary" type="submit" name="action" value="create">Create skill</button>
    </form>
  </details>
  <ul aria-label="Skills">{{range .Skills}}
    <li class="skill-line">
      <div class="skill-label"><strong><a href="/app/canvases/{{.ID}}">{{.Name}}</a></strong>{{if .Official}} · Official{{end}}
      {{if .Description}}<p>{{.Description}}</p>{{end}}
      {{if eq $.Filter "owned"}}
      <details><summary>Edit skill · {{.Name}}</summary>
        <form class="skill-form" method="post" action="/app/skills">
          <input type="hidden" name="_csrf" value="{{$.CSRF}}">
          <input type="hidden" name="skill" value="{{.ID}}">
          <input type="hidden" name="filter" value="owned">
          <label>Skill name<input name="display_name" maxlength="255" value="{{.Name}}" required></label>
          <label>Description<input name="description" maxlength="400" value="{{.Description}}"></label>
          <label>Example prompt<input name="example_prompt" maxlength="200" value="{{.Prompt}}"></label>
          <a href="/app/canvases/{{.ID}}">Edit instructions in canvas</a>
          <button class="v-btn primary" name="action" value="update">Save changes</button>
        </form>
        <form class="skill-form" method="post" action="/app/skills">
          <input type="hidden" name="_csrf" value="{{$.CSRF}}">
          <input type="hidden" name="skill" value="{{.ID}}">
          <input type="hidden" name="filter" value="owned">
          <label><input type="checkbox" name="confirm" required> Permanently delete this canvas and remove the skill from all libraries and sets.</label>
          <button class="v-btn" name="action" value="delete" aria-label="Delete skill · {{.Name}}">Delete skill</button>
        </form>
      </details>{{end}}</div>
      {{if .InheritedOnly}}<span>Enabled by a <a href="/app/skills?filter=sets">skill set</a> or workspace policy</span>{{else}}
      <form method="post" action="/app/skills">
        <input type="hidden" name="_csrf" value="{{$.CSRF}}">
        <input type="hidden" name="skill" value="{{.ID}}">
        <input type="hidden" name="filter" value="{{$.Filter}}">
        {{if .Enabled}}<button class="v-btn" name="action" value="library.remove" aria-label="Remove from library · {{.Name}}">Remove from library</button>
        {{else}}<button class="v-btn primary" name="action" value="library.add" aria-label="Add to library · {{.Name}}">Add to library</button>{{end}}
      </form>{{end}}
    </li>{{else}}<li class="v-empty">No skills here yet. Create one or browse <a href="/app/skills?filter=accessible">all skills</a>.</li>{{end}}
  </ul>
  {{end}}
</main>{{template "shell-close" .Shell}}{{end}}`)

type skillSetView struct {
	domain.Skill
	Included, Available []domain.Skill
}

func (h Handler) skills(w http.ResponseWriter, r *http.Request) {
	p, csrf, ok := h.developerPrincipal(w, r)
	if !ok {
		return
	}
	q := domain.SkillRequest{Workspace: p.WorkspaceID, Actor: p.UserID, Action: "list", Filter: r.URL.Query().Get("filter")}
	if q.Filter != "sets" && q.Filter != "accessible" && q.Filter != "owned" {
		q.Filter = "library"
	}
	if r.Method == http.MethodPost {
		f, ok := h.decodeMutation(w, r, "The skill could not be changed.")
		if !ok {
			return
		}
		q.Action, q.Set = strings.CutPrefix(f["action"], "set.")
		q.ID = f["skill"]
		switch f["action"] {
		case "set.create", "set.update":
			q.Name = strings.TrimSpace(f["display_name"])
			q.Fields = []string{"display_name"}
		case "set.items.add", "set.items.remove":
			q.Items = []string{f["item"]}
		case "update":
			q.Name, q.Description, q.Prompt = f["display_name"], f["description"], f["example_prompt"]
			q.Fields = []string{"display_name", "description", "example_prompt"}
		case "delete":
			if f["confirm"] != "on" {
				h.writeMutationError(w, r, http.StatusBadRequest, "Confirm deletion", "Check the box to delete the canvas and its skill.")
				return
			}
		case "create":
			q.ID = ""
			q.Name = strings.TrimSpace(f["display_name"])
			q.Description = f["description"]
			q.Instructions = f["instructions"]
		case "library.add", "library.remove", "set.library.add", "set.library.remove", "set.delete":
		default:
			h.writeMutationError(w, r, http.StatusBadRequest, "Unknown action", "Open Skills and try again.")
			return
		}
		_, err := h.Messages.SkillCatalog(r.Context(), q)
		if err != nil {
			switch {
			case errors.Is(err, store.ErrInvalidArgument) && q.Action == "items.add":
				h.writeMutationError(w, r, http.StatusBadRequest, "This set is full", "Remove a skill before adding another.")
			case errors.Is(err, store.ErrInvalidArgument):
				h.writeMutationError(w, r, http.StatusBadRequest, "Check the skill details", "Use a name of up to 255 characters. Skill descriptions can have up to 400 characters and example prompts up to 200. Instructions cannot be blank.")
			case errors.Is(err, store.ErrNotFound):
				h.writeMutationError(w, r, http.StatusNotFound, "Skill or set unavailable", "It may have been deleted, or your access to its canvas changed.")
			case errors.Is(err, store.ErrConflict):
				h.writeMutationError(w, r, http.StatusConflict, "The library changed", "Refresh your library and try again.")
			default:
				h.writeStoreError(w, err, "Skills are temporarily unavailable.")
			}
			return
		}
		target := url.Values{"changed": {f["action"]}, "filter": {f["filter"]}}
		if q.Set {
			target.Set("filter", "sets")
		}
		http.Redirect(w, r, "/app/skills?"+target.Encode(), http.StatusSeeOther)
		return
	}
	filter := q.Filter
	if filter == "sets" {
		q.Set, q.Filter = true, "owned"
	}
	rows, err := h.Messages.SkillCatalog(r.Context(), q)
	if err != nil {
		h.writeStoreError(w, err, "Skills are temporarily unavailable.")
		return
	}
	var sets []skillSetView
	if q.Set && len(rows) > 0 {
		q.Set, q.Filter = false, "accessible"
		available, err := h.Messages.SkillCatalog(r.Context(), q)
		if err != nil {
			h.writeStoreError(w, err, "Skills are temporarily unavailable.")
			return
		}
		byID := make(map[string]domain.Skill, len(available))
		for _, item := range available {
			byID[item.ID] = item
		}
		for _, set := range rows {
			view := skillSetView{Skill: set}
			for _, id := range set.Items {
				item, ok := byID[id]
				if !ok {
					item = domain.Skill{ID: id}
				}
				view.Included = append(view.Included, item)
			}
			for _, item := range available {
				if !slices.Contains(set.Items, item.ID) {
					view.Available = append(view.Available, item)
				}
			}
			sets = append(sets, view)
		}
	}
	notice := map[string]string{
		"create": "Skill created.", "update": "Skill updated.", "delete": "Skill and canvas deleted.", "library.add": "Skill added to library.", "library.remove": "Personal selection removed.",
		"set.create": "Set created.", "set.update": "Set renamed.", "set.delete": "Set deleted.",
		"set.items.add": "Skill added to set.", "set.items.remove": "Skill removed from set.",
		"set.library.add": "Set enabled.", "set.library.remove": "Set disabled.",
	}[r.URL.Query().Get("changed")]
	h.writeHTML(w, skillTemplate, map[string]any{"Shell": h.newShell(r, p, shellRequest{}), "CSRF": csrf, "Filter": filter, "Skills": rows, "Sets": sets, "SetLimit": domain.SkillSetLimit, "Notice": notice}, http.StatusOK, "skills rendering unavailable")
}
