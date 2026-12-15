package web

import (
	"slices"

	"github.com/sameoldchat/sameoldchat/internal/appmanifest"
	"github.com/sameoldchat/sameoldchat/internal/auth"
)

type appScopePicker struct {
	Kind, Label string
	Options     []scopeConsentView
}

func appScopePickers() []appScopePicker {
	scopes := auth.AllScopes()
	slices.Sort(scopes)
	var bot, user []string
	for _, scope := range scopes {
		if appmanifest.AppLevelScope(scope) {
			continue
		}
		if !appmanifest.UserTokenOnlyScope(scope) {
			bot = append(bot, scope)
		}
		if !appmanifest.BotTokenOnlyScope(scope) {
			user = append(user, scope)
		}
	}
	return []appScopePicker{{"bot", "Bot", scopeConsentViews(bot)}, {"user", "User", scopeConsentViews(user)}}
}

const appEditorStyle = `
.layout{width:100%;min-width:0;overflow-wrap:anywhere}
.layout h1,.layout h2,.layout h3{letter-spacing:-.02em;line-height:1.25}
.layout .heading p{margin:6px 0}.layout .heading{padding-bottom:12px;margin-bottom:16px}
.layout .card{min-width:0;border-radius:8px}.layout .grid{grid-template-columns:minmax(195px,26%) minmax(0,1fr);gap:18px}
.layout aside.card{background:none;border:none;padding:0 12px 0 0}.layout aside h2,.settings-nav summary{font-size:14px;color:var(--muted)}
.layout .app-list{gap:1px}.layout .app-link{border:0;background:none;padding:8px 10px}.layout .app-link:hover,.app-nav a:hover{background:var(--panel)}
.layout .app-link[aria-current=page]{background:var(--ok);color:var(--on-strong);box-shadow:none}.layout .app-link[aria-current=page] small{color:inherit}
.settings-nav{margin:14px 0;padding-top:12px;border-top:1px solid var(--line)}
.settings-nav summary,.uninstall summary{cursor:pointer;font-weight:600}.uninstall{margin-top:12px}.app-nav{display:grid;font-size:14px}
.app-nav a{padding:7px 8px;text-decoration:none;color:var(--text);border-radius:5px}
.layout .button{cursor:pointer;font-size:14px;display:inline-block;text-decoration:none;line-height:1.3}
.layout .button:hover{filter:brightness(.93)}.layout .button:disabled{opacity:.55;cursor:not-allowed}
.layout .section-row{display:flex;align-items:center;gap:12px;flex-wrap:wrap;justify-content:space-between}
.layout .section-row a,.layout .actions a,.layout summary{min-height:28px;line-height:1.55}.layout .section-row h2{margin-bottom:0}.layout .section-row+.meta{margin-top:9px}
.layout :is(input:not([type=hidden],[type=checkbox]),select){width:100%;min-width:0;border:1px solid var(--field-line);border-radius:5px;padding:8px 10px;background:var(--bg);color:var(--text);font:inherit}
.layout :is(input[type=checkbox]){width:17px;height:17px;accent-color:var(--ok);flex:none}
.layout :is(input,select,textarea,button,summary,a):focus-visible{outline:3px solid var(--action);outline-offset:2px}
.layout .field{font-weight:600;min-width:0}.layout .field input,.layout .field select{font-weight:400}
.settings-group,.app-editor details{padding:14px 0;border-top:1px solid var(--line);scroll-margin-top:12px}
.app-editor summary{font-weight:700;font-size:17px;cursor:pointer}
.app-editor summary::marker{color:var(--muted);font-size:13px}
.settings-group h3,.app-editor h3{margin:0 0 6px;font-size:17px}
.settings-group p,.app-editor p,.app-editor small{color:var(--muted);line-height:1.45;font-size:14px;margin:6px 0 12px}
.app-toggle{display:flex;align-items:center;gap:8px;margin:12px 0;font-weight:600}
.app-editor .scope-list{padding:0;list-style:none;margin:10px 0}
.app-editor .scope-list li{display:flex;gap:10px;justify-content:space-between;align-items:center;padding:9px 0;border-bottom:1px solid var(--line)}
.app-editor .scope-list small{display:block;margin:3px 0}.app-editor .scope-list button{font-size:13px;padding:5px 8px}
.app-editor code,.layout .secret code,.layout .meta{font-family:ui-monospace,SFMono-Regular,Consolas,monospace}
.layout .app-editor [hidden],.layout [hidden]{display:none}
.layout .app-editor .editor-note{color:var(--danger);font-weight:600}
.layout .app-editor .command-row{padding:12px;border:1px solid var(--line);border-radius:6px;margin:8px 0}
.layout .app-editor .command-row .field{margin:0 0 8px}
.layout .manifest-source{border-top:1px solid var(--line);padding-top:14px;margin-top:0;font-size:17px}
.layout .manifest-source textarea{min-height:270px;white-space:pre;overflow:auto}
.layout .app-save{margin-bottom:16px}.layout .app-save small{color:var(--muted)}
.layout .secret{overflow-wrap:anywhere}.layout .settings-group form.inline{display:inline-block;margin-bottom:5px}
.layout .app-token-table{table-layout:fixed}.layout .app-token-table td,.layout .app-token-table th{padding:6px 4px;overflow-wrap:anywhere}
@media(max-width:850px){.layout .grid{grid-template-columns:minmax(0,1fr)}.layout aside.card{padding:0}.layout .app-list{max-height:150px;overflow:auto;padding:3px}.app-nav{display:flex;flex-wrap:wrap;margin:8px 0;padding-top:6px}.layout .card{padding:14px}.layout .app-token-table{table-layout:auto}.layout .button{min-height:36px}.layout .secret dl{grid-template-columns:minmax(0,1fr)}}
`

const appEditorMarkup = `
<div id="app-editor" class="app-editor" hidden>
  <p class="editor-note" id="editor-error" role="alert" hidden></p>
  <div id="editor-fields">
    <details id="basic" open><summary>Basic Information</summary>
      <label class="field">App name<input data-setting="display_information.name" maxlength="35" autocomplete="off"></label>
      <label class="field">Short description<input data-setting="display_information.description" maxlength="140"></label>
    </details>
    <details id="permissions"><summary>OAuth &amp; Permissions</summary>
      <p>Request only what your app needs. After saving a scope change, reinstall the app to grant access.</p>
      {{range .Pickers}}
      <div data-scopes="{{.Kind}}">
        <label class="field">{{.Label}} Token Scopes<select data-add-scope><option value="">Add an OAuth scope</option>{{range .Options}}<option value="{{.Name}}" data-description="{{.Description}}">{{.Name}} — {{.Description}}</option>{{end}}</select></label>
        <ul class="scope-list" aria-label="Selected {{.Kind}} scopes"></ul>
      </div>
      {{end}}
      <label class="field">Redirect URLs<input data-list="oauth_config.redirect_urls" placeholder="https://example.com/oauth/callback"></label>
      <p>Separate callback URLs with commas. You can install in your development workspace without a redirect.</p>
      <label class="app-toggle"><input type="checkbox" data-setting="settings.token_rotation_enabled">Enable token rotation</label>
    </details>
    <details id="webhooks"><summary>Incoming Webhooks</summary>
      <label class="app-toggle"><input type="checkbox" id="activate-hook">Activate Incoming Webhooks</label>
      <p>Save the app, then install it to select a channel. Each approval creates a separate webhook URL.</p>
    </details>
    <details id="socket"><summary>Socket Mode</summary>
      <label class="app-toggle"><input type="checkbox" data-setting="settings.socket_mode_enabled">Enable Socket Mode</label>
      <p>Receive events, commands and interactive payloads over WebSocket. Save first, then generate an app-level token with <code>connections:write</code>.</p>
    </details>
    <details id="events"><summary>Event Subscriptions</summary>
      <p data-transport-hint></p>
      <label class="field">Events Request URL<input data-setting="settings.event_subscriptions.request_url" placeholder="https://example.com/slack/events"></label>
      <label class="field">Subscribe to bot events<input data-list="settings.event_subscriptions.bot_events" placeholder="app_mention, message.channels"></label>
      <label class="field">Subscribe to events on behalf of users<input data-list="settings.event_subscriptions.user_events" placeholder="reaction_added, reaction_removed"></label>
      <p>Separate event names with commas. Check OAuth &amp; Permissions for the corresponding scopes.</p>
      <p class="editor-note" data-event-warning hidden></p>
    </details>
    <details id="interactive"><summary>Interactivity &amp; Shortcuts</summary>
      <label class="app-toggle"><input type="checkbox" data-setting="settings.interactivity.is_enabled">Enable interactivity</label>
      <label class="field">Interactivity Request URL<input data-setting="settings.interactivity.request_url" placeholder="https://example.com/slack/actions"></label>
      <label class="field">Options Load URL<input data-setting="settings.interactivity.message_menu_options_url" placeholder="https://example.com/slack/options"></label>
      <div id="shortcut-list"></div><button class="button secondary" type="button" id="add-shortcut">Create shortcut</button>
    </details>
    <details id="commands"><summary>Slash Commands</summary>
      <p>Creating a command adds the <code>commands</code> scope. Each command needs an HTTPS request URL or Socket Mode.</p>
      <div id="command-list"></div><button class="button secondary" type="button" id="add-command">Create command</button>
    </details>
    <details id="home"><summary>App Home</summary>
      <label class="app-toggle"><input type="checkbox" data-setting="features.app_home.home_tab_enabled">Show Home tab</label>
      <label class="app-toggle"><input type="checkbox" data-setting="features.app_home.messages_tab_enabled">Show Messages tab</label>
      <label class="app-toggle"><input type="checkbox" data-setting="features.app_home.messages_tab_read_only_enabled">Make Messages read-only</label>
    </details>
  </div>
</div>
`

// The textarea remains the only submitted manifest. Parse on raw edits and
// patch only the selected property on guided edits so extensions survive.
const appEditorScript = `<script>
(function(){
  'use strict';
  const editor=document.querySelector('#app-editor'), source=document.querySelector('#manifest');
  if(!editor||!source)return;
  const fields=editor.querySelector('#editor-fields'), error=editor.querySelector('#editor-error');
  const controls=Array.from(fields.querySelectorAll('[data-setting],[data-list]'));
  const hook=fields.querySelector('#activate-hook'), original=source.value;
  const navigation=document.querySelector('.settings-nav');
  if(navigation&&window.matchMedia('(max-width:850px)').matches)navigation.open=false;
  let manifest;
  const object=value=>value!==null&&typeof value==='object'&&!Array.isArray(value);
  function get(path){return path.split('.').reduce((value,key)=>object(value)?value[key]:undefined,manifest)}
  function set(path,value){
    const keys=path.split('.'),key=keys.pop();
    let node=manifest;
    for(const name of keys){
      if(!Object.hasOwn(node,name))node[name]={};
      node=node[name];
    }
    if(value==='')delete node[key];else node[key]=value;
  }
  function markDirty(){
    const dirty=source.hasAttribute('data-submitted')||source.value!==original;
    document.querySelectorAll('[data-saved-settings]').forEach(node=>node.hidden=dirty);
    document.querySelectorAll('[data-unsaved]').forEach(node=>node.hidden=!dirty);
  }
  function hints(){
    const socket=get('settings.socket_mode_enabled');
    fields.querySelector('[data-transport-hint]').textContent=socket?'Socket Mode is enabled. No public Events Request URL is required.':'Use an HTTPS endpoint that answers the URL verification challenge, or enable Socket Mode.';
    const scopeFor={app_mention:'app_mentions:read','message.channels':'channels:history','message.groups':'groups:history','message.im':'im:history','message.mpim':'mpim:history',reaction_added:'reactions:read',reaction_removed:'reactions:read',file_shared:'files:read',link_shared:'links:read'};
    const missing=new Set();
    for(const kind of ['bot','user']){
      const scopes=get('oauth_config.scopes.'+kind)||[];
      for(const event of get('settings.event_subscriptions.'+kind+'_events')||[]){
        if(Object.hasOwn(scopeFor,event)&&!scopes.includes(scopeFor[event]))missing.add(kind+' scope '+scopeFor[event]);
      }
    }
    const warning=fields.querySelector('[data-event-warning]');
    warning.hidden=!missing.size;
    warning.textContent=missing.size?'To receive these events, add the '+Array.from(missing).join(' and ')+'.':'';
  }
  function commit(){
    source.value=JSON.stringify(manifest,null,2);
    markDirty();hints();
  }
  function button(label,action){
    const node=document.createElement('button');
    node.type='button';node.className='button secondary';node.textContent=label;
    node.addEventListener('click',action);
    return node;
  }
  function changeScope(kind,scope,add){
    const path='oauth_config.scopes.'+kind;
    const values=new Set(get(path)||[]);
    if(add)values.add(scope);else values.delete(scope);
    set(path,Array.from(values));
    if(scope==='incoming-webhook')set('settings.incoming_webhooks.incoming_webhooks_enabled',add);
    commit();showScopes();
  }
  function showScopes(){
    for(const picker of fields.querySelectorAll('[data-scopes]')){
      const kind=picker.dataset.scopes, select=picker.querySelector('select'), list=picker.querySelector('ul');
      const selected=get('oauth_config.scopes.'+kind)||[];
      list.replaceChildren();select.value='';
      for(const option of select.options)option.disabled=selected.includes(option.value);
      for(const name of selected){
        const row=document.createElement('li'), group=document.createElement('div'), label=document.createElement('code');
        label.textContent=name;group.append(label);
        const option=Array.from(select.options).find(item=>item.value===name);
        if(option){
          const description=document.createElement('small');
          description.textContent=option.dataset.description;group.append(description);
        }
        const remove=button('Remove',()=>{changeScope(kind,name,false);select.focus()});
        remove.setAttribute('aria-label','Remove '+kind+' scope '+name);
        row.append(group,remove);list.append(row);
      }
    }
    hook.checked=(get('oauth_config.scopes.bot')||[]).includes('incoming-webhook');
  }
  for(const picker of fields.querySelectorAll('[data-scopes]')){
    picker.querySelector('select').addEventListener('change',e=>{if(e.target.value)changeScope(picker.dataset.scopes,e.target.value,true)});
  }
  hook.addEventListener('change',()=>changeScope('bot','incoming-webhook',hook.checked));
  for(const control of controls){
    control.addEventListener('input',()=>{
      const value=control.type==='checkbox'?control.checked:control.dataset.list?
        Array.from(new Set(control.value.split(',').map(item=>item.trim()).filter(Boolean))):control.value;
      set(control.dataset.setting||control.dataset.list,value);commit();
    });
  }
  const builders=[
    {name:'command',path:'features.slash_commands',initial:{command:'/',description:''},labels:{command:'Command',description:'Command description',url:'Command Request URL',usage_hint:'Usage hint'}},
    {name:'shortcut',path:'features.shortcuts',initial:{type:'global',name:'',callback_id:'',description:''},labels:{name:'Shortcut name',type:'Shortcut type',callback_id:'Callback ID',description:'Shortcut description'}}
  ];
  function rows(builder){
    const list=fields.querySelector('#'+builder.name+'-list'),items=get(builder.path)||[];
    list.replaceChildren();
    items.forEach((item,index)=>{
      const row=document.createElement('div');row.className='command-row';
      for(const [key,title] of Object.entries(builder.labels)){
        const label=document.createElement('label'),input=document.createElement(key==='type'?'select':'input');
        label.className='field';label.textContent=title;
        if(key==='type')input.append(new Option('Global','global'),new Option('On messages','message'));
        input.value=item[key]||'';
        input.addEventListener('input',()=>{if(input.value)item[key]=input.value;else delete item[key];commit()});
        label.append(input);row.append(label);
      }
      row.append(button('Remove '+builder.name,()=>{
        items.splice(index,1);rows(builder);commit();fields.querySelector('#add-'+builder.name).focus();
      }));list.append(row);
    });
  }
  for(const builder of builders){
    fields.querySelector('#add-'+builder.name).addEventListener('click',()=>{
      set(builder.path,[...(get(builder.path)||[]),{...builder.initial}]);
      if(builder.name==='shortcut'){
        set('settings.interactivity.is_enabled',true);
        fields.querySelector('[data-setting="settings.interactivity.is_enabled"]').checked=true;
      }
      changeScope('bot','commands',true);rows(builder);
      fields.querySelector('#'+builder.name+'-list .command-row:last-child input').focus();
    });
  }
  function load(){
    markDirty();
    try{
      manifest=JSON.parse(source.value,(key,value)=>{
        if(typeof value==='number'&&(!Number.isFinite(value)||Math.abs(value)>Number.MAX_SAFE_INTEGER))throw Error();
        return value;
      });
      if(!object(manifest))throw Error();
      for(const path of ['display_information','features','features.app_home','oauth_config','oauth_config.scopes','settings','settings.event_subscriptions','settings.interactivity','settings.incoming_webhooks']){
        if(get(path)!==undefined&&!object(get(path)))throw Error();
      }
      for(const path of ['oauth_config.scopes.bot','oauth_config.scopes.user',...controls.map(n=>n.dataset.list).filter(Boolean)]){
        const list=get(path);
        if(list!==undefined&&(!Array.isArray(list)||!list.every(v=>typeof v==='string')))throw Error();
      }
      for(const builder of builders){
        const entries=get(builder.path);
        if(entries!==undefined&&(!Array.isArray(entries)||!entries.every(object)))throw Error();
        rows(builder);
      }
      for(const control of controls){
        const value=get(control.dataset.setting||control.dataset.list);
        if(control.type==='checkbox')control.checked=value===true;
        else control.value=control.dataset.list?(value||[]).join(', '):value||'';
      }
      showScopes();hints();fields.hidden=false;error.hidden=true;
    }catch{
      fields.hidden=true;error.hidden=false;
      error.textContent='The settings editor can’t read this manifest. Continue in the JSON editor below.';
    }
  }
  source.addEventListener('input',load);
  editor.hidden=false;load();
  function reveal(){
    const section=document.getElementById(location.hash.slice(1));
    if(section&&editor.contains(section)&&section.tagName==='DETAILS'){
      section.open=true;section.querySelector('summary').focus();
    }
  }
  window.addEventListener('hashchange',reveal);reveal();
})();
</script>`
