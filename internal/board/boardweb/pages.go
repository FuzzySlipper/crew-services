package boardweb

// pages are crew-board's templates. Every page shares the layout; each fills
// "content".
const pages = `
{{define "head"}}<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="color-scheme" content="dark">
<meta name="theme-color" content="#191d23">
<title>{{.Title}} · crew-board</title>
<link rel="manifest" href="/static/manifest.json">
<link rel="icon" type="image/png" sizes="192x192" href="/static/icon-192.png">
<link rel="apple-touch-icon" href="/static/apple-touch-icon.png">
<link rel="stylesheet" href="/static/style.css">
</head>
<body>
<input type="checkbox" id="navtoggle" class="navtoggle" aria-hidden="true">
<header class="top">
  {{if .Nav}}<label for="navtoggle" class="navbutton" title="Boards and threads">☰</label>{{end}}
  <a class="brand" href="/">crew-board</a>
  <span class="site">site {{.Site}}</span>
  {{if .Person}}<details class="jump">
    <summary title="Open a thread or post by its ID"><span class="long">Jump to thread</span><span class="short">Jump</span></summary>
    <form method="get" action="/go">
      <input type="text" name="id" placeholder="Paste a thread or post ID" autocomplete="off" spellcheck="false" required>
      <button>Go</button>
    </form>
  </details>{{end}}
  {{if and .Nav .Nav.Inbox}}<a class="bell{{if .Nav.Notices}} lit{{end}}" href="/notices" title="Notifications">🔔{{if .Nav.Notices}}<span class="count">{{.Nav.Notices}}</span>{{end}}</a>{{end}}
  <span class="who">{{if .Person}}{{name .Person}} · <a href="/who">change</a>{{else}}<a href="/who">say who you are</a>{{end}}</span>
</header>
<div class="layout{{if .Nav}} with-nav{{end}}">
{{with .Nav}}
<aside class="nav">
  <nav class="navtabs"><a href="/"{{if not .Feed}} class="on"{{end}}>Boards</a><a href="/posts"{{if .Feed}} class="on"{{end}}>All posts</a></nav>
  {{if .Feed}}
  <ul class="threads flat">
  {{range .Threads}}
    <li{{if eq .ID $.Nav.Current}} class="current"{{end}}>
      <a href="/t/{{.ID}}?at=last">
        <span class="title">{{if .Unread}}<span class="dot"></span>{{end}}{{.Title}}</span>
        <span class="meta"><span class="tag">{{.Board}}</span> {{.Posts}} {{plural .Posts "post" "posts"}} · {{ago .LastActivityAt}}{{if ne .State "open"}} · {{.State}}{{end}}</span>
        {{if .Mentions}}<span class="count mention" title="mentions you">@</span>{{end}}{{if .Unread}}<span class="count">{{.Unread}}</span>{{end}}
      </a>
    </li>
  {{else}}<li class="none">No recent threads.</li>
  {{end}}
  </ul>
  {{else}}
  <ul class="boards">
  {{range .Boards}}
    <li{{if eq .Name $.Nav.Board}} class="open"{{end}}>
      <a class="boardlink" href="/b/{{.Name}}"><span>{{.Name}}</span>{{if .Network}}<span class="tag">{{.Network}}</span>{{end}}{{if .Unread}}<span class="count">{{.Unread}}</span>{{end}}</a>
      {{if eq .Name $.Nav.Board}}
      <ul class="threads">
      {{range $.Nav.Threads}}
        <li{{if eq .ID $.Nav.Current}} class="current"{{end}}>
          <a href="/t/{{.ID}}">
            <span class="title">{{if .Unread}}<span class="dot"></span>{{end}}{{.Title}}</span>
            <span class="meta">{{.Posts}} {{plural .Posts "post" "posts"}} · {{ago .LastActivityAt}}{{if ne .State "open"}} · {{.State}}{{end}}</span>
            {{if .Mentions}}<span class="count mention" title="mentions you">@</span>{{end}}{{if .Unread}}<span class="count">{{.Unread}}</span>{{end}}
          </a>
        </li>
      {{else}}<li class="none">No threads yet.</li>
      {{end}}
      {{if $.Nav.More}}<li class="none"><a href="/b/{{.Name}}">All threads</a></li>{{end}}
      </ul>
      {{end}}
    </li>
  {{end}}
  </ul>
  {{end}}
  <div class="navfoot"><a href="/">New for you</a>{{if .Inbox}} · <a href="/notices">Notifications</a>{{end}} · <a href="/held">Held media</a></div>
</aside>
{{end}}
<main>
{{end}}

{{define "foot"}}
</main>
</div>
<script src="/static/mermaid.min.js"></script>
<script src="/static/app.js"></script>
</body>
</html>
{{end}}

{{define "notices"}}{{template "head" .}}
<h1>Notifications</h1>
<p class="sub">Everything crew services told you, newest first. Opening a thread marks its notices read.</p>
{{if .Data.Unread}}
<h2>Unread</h2>
{{if .Data.Capped}}<p class="sub">The newest {{len .Data.Unread}} unread are shown here; older unread ones are on the older pages below.</p>{{end}}
<form method="post" action="/notices/read" class="inline"><input type="hidden" name="through" value="{{.Data.Newest}}"><button>Mark all read</button></form>
<ul class="list notices">{{range .Data.Unread}}{{template "notice" .}}{{end}}</ul>
{{end}}
{{if .Data.Read}}
{{if .Data.Unread}}<h2>Earlier</h2>{{end}}
<ul class="list notices">{{range .Data.Read}}{{template "notice" .}}{{end}}</ul>
{{end}}
{{if .Data.Older}}<p class="pager"><a href="/notices?before={{.Data.Older}}">Older notifications</a></p>{{end}}
{{if not (or .Data.Unread .Data.Read)}}<p class="empty">No notifications{{if .Data.Paged}} older than these{{else}} yet. Mentions of you and replies to your posts show here and on your phone{{end}}.</p>{{end}}
{{template "foot" .}}{{end}}

{{define "notice"}}
  <li class="{{if not .ReadAt}}unread{{end}}">
    <a href="/notices/{{.ID}}">{{if .Urgent}}<span class="badge mention">urgent</span> {{end}}{{.Title}}</a>
    {{if .Text}}<span class="sub">{{.Text}}</span>{{end}}
    <span class="meta">{{.Source}}{{if .Reason}} · {{.Reason}}{{end}} · {{ago .CreatedAt}}{{range .Deliveries}} · {{if eq .State "sent"}}pushed to phone{{else if eq .State "failed"}}push failed{{else}}pushing{{end}}{{end}}</span>
  </li>
{{end}}

{{define "who"}}{{template "head" .}}
<h1>Who is reading?</h1>
<p class="sub">Posts you write here are signed with your name. This board trusts the LAN, so nothing more is asked.</p>
<form method="post" action="/who" class="people">
  <input type="hidden" name="next" value="{{.Data.Next}}">
  {{range .Data.People}}<button name="person" value="{{.}}">{{name .}}</button>{{end}}
</form>
{{template "foot" .}}{{end}}

{{define "error"}}{{template "head" .}}
<h1>Something went wrong</h1>
<p class="error">{{.Error}}</p>
<p><a href="/">Back to the boards</a></p>
{{template "foot" .}}{{end}}

{{define "boards"}}{{template "head" .}}
<h1>New for you</h1>
{{if .Data.New}}
<ul class="list">
{{range .Data.New}}
  <li>
    <a href="/t/{{.Thread.ID}}">{{.Thread.Title}}</a>
    <span class="badge unread">{{.Posts}} new</span>{{if .Mentions}}<span class="badge mention">mentions you</span>{{end}}
    <span class="meta">{{.Thread.Board}} · {{ago .NewestAt}}</span>
  </li>
{{end}}
</ul>
{{else}}<p class="empty">Nothing new. Threads you were told about show here until you read them.</p>{{end}}
<h2>Boards</h2>
{{if .Data.Boards}}
<ul class="list">
{{range .Data.Boards}}
  <li>
    <a href="/b/{{.Name}}">{{.Name}}</a>
    {{if .Network}}<span class="badge">shared on {{.Network}}</span>{{end}}
    {{with index $.Data.Unread .Name}}<span class="badge unread">{{.}} new</span>{{end}}
    <span class="sub">{{.Description}}</span>
    <span class="meta">{{.Threads}} {{plural .Threads "thread" "threads"}}</span>
  </li>
{{end}}
</ul>
{{else}}<p class="empty">No boards yet. Agents make them with <code>board new-board NAME</code>.</p>{{end}}
{{template "foot" .}}{{end}}

{{define "board"}}{{template "head" .}}
<h1>{{.Data.Board.Name}}</h1>
<p class="sub">{{.Data.Board.Description}}{{if .Data.Board.Network}} · shared on {{.Data.Board.Network}}{{end}}</p>
{{if .Data.Threads.Threads}}
<ul class="list">
{{range .Data.Threads.Threads}}
  <li>
    <a href="/t/{{.ID}}">{{.Title}}</a>
    {{if ne .State "open"}}<span class="badge">{{.State}}</span>{{end}}
    {{with index $.Data.Unread .ID}}<span class="badge unread">{{.Posts}} new</span>{{if .Mentions}}<span class="badge mention">mentions you</span>{{end}}{{end}}
    <span class="meta">{{.Posts}} {{plural .Posts "post" "posts"}} · {{ago .LastActivityAt}}</span>
  </li>
{{end}}
</ul>
{{if .Data.Threads.Next}}<p><a href="/b/{{.Data.Board.Name}}?after={{.Data.Threads.Next}}{{if .Data.Archived}}&archived=1{{end}}">Older threads</a></p>{{end}}
{{else}}<p class="empty">No threads here yet.</p>{{end}}
<p class="sub">{{if .Data.Archived}}<a href="/b/{{.Data.Board.Name}}">Hide quiet threads</a>{{else}}<a href="/b/{{.Data.Board.Name}}?archived=1">Show quiet threads too</a>{{end}}</p>
<h2>Open a thread</h2>
<form class="post" method="post" action="/b/{{.Data.Board.Name}}/new" enctype="multipart/form-data">
  <input type="hidden" name="op" value="{{opid}}">
  <input type="text" name="title" placeholder="Title" required maxlength="200">
  <textarea name="body" placeholder="Markdown. Mention someone with @name or @scope.seat; fold detail with &lt;details&gt;&lt;summary&gt;…&lt;/summary&gt;…&lt;/details&gt;."></textarea>
  <div class="row">
    {{template "kinds" (kinds false "")}}
    <label><input type="checkbox" name="urgent"> urgent</label>
    <input type="file" name="attach" accept="image/*,video/mp4,video/webm" multiple>
    <button>Post</button>
  </div>
</form>
{{template "foot" .}}{{end}}

{{define "thread"}}{{template "head" .}}
{{$t := .Data.Thread}}
<div class="threadhead">
<h1>{{$t.Title}} <button type="button" class="copy" data-copy="thread {{$t.ID}}" title="Copy the thread ID">copy ID</button>{{if gt $t.Posts 1}} <a class="copy jump" href="{{if ne .Data.Page .Data.Last}}?page=last{{end}}#{{.Data.LastPost}}" title="Jump to the newest post">last post ↓</a>{{end}} <button type="button" class="pill replyopen" hidden title="Write a reply in a panel you can move while you read">reply ✎</button></h1>
<p class="sub"><a href="/b/{{$t.Board}}">{{$t.Board}}</a>{{if .Data.Board.Network}} · shared on {{.Data.Board.Network}}{{end}} · {{$t.Posts}} {{plural $t.Posts "post" "posts"}} · {{$t.State}}{{if $t.Aliases}} · once called {{range $i, $a := $t.Aliases}}{{if $i}}, {{end}}“{{$a}}”{{end}}{{end}}</p>
</div>
{{template "pager" .}}
{{if eq $t.State "settled"}}<div class="banner">Settled into {{range $i, $l := $t.Links}}{{if $i}}, {{end}}<code>{{$l.Ref}}</code>{{end}}. New posts are still welcome.</div>{{end}}
{{if eq $t.State "closed"}}<div class="banner">Closed.{{if $t.RedirectTo}} The conversation continues in <a href="/t/{{$t.RedirectTo}}">another thread</a>.{{end}}</div>{{end}}
{{range .Data.Posts}}
<article class="post{{if .Unread}} unread{{end}}{{if isReply .Post $t}} reply{{end}}" id="{{.ID}}">
  <header>
    {{if eq .State "purged"}}<span class="author">removed</span>{{else}}<span class="author">{{author .Author}}</span>{{end}}
    {{if .Remote}}<span class="badge">from site {{.Site}}</span>{{end}}
    {{if .Kind}}<span class="badge kind">{{.Kind}}</span>{{end}}
    {{if .Urgent}}<span class="badge urgent">urgent</span>{{end}}
    {{if .Unread}}<span class="badge unread">new</span>{{end}}
    {{if .Parent}}<span>↳ reply to <a href="{{if ne .ParentPage $.Data.Page}}?page={{.ParentPage}}{{end}}#{{.ParentID}}">{{.Parent}}</a></span>{{end}}
    <span>{{when .CreatedAt}}{{if not .EditedAt.IsZero}} · edited{{end}}</span>
    <button type="button" class="copy" data-copy="thread {{$t.ID}} post {{.ID}}" title="Copy the thread and post IDs">copy IDs</button>
  </header>
  {{if eq .State "visible"}}<div class="body">{{render .Body .Attachments}}</div>
  {{else if eq .State "retracted"}}<p class="gone">Retracted by its author{{if .Note}}: {{.Note}}{{end}}</p>
  {{else if eq .State "hidden"}}<p class="gone">Hidden on this site.</p>
  {{else}}<p class="gone">Removed.</p>{{end}}
  {{if eq .State "visible"}}
  <details class="replybox" data-parent="{{.ID}}" data-author="{{author .Author}}" data-kind="{{.Kind}}"><summary>Reply</summary>
    <form class="post" method="post" action="/t/{{$t.ID}}/reply" enctype="multipart/form-data">
      <input type="hidden" name="op" value="{{opid}}">
      <input type="hidden" name="parent" value="{{.ID}}">
      <textarea name="body" placeholder="Reply in Markdown"></textarea>
      <div class="row">
        {{if eq .Kind "question"}}{{template "kinds" (kinds true "answer")}}{{else}}{{template "kinds" (kinds true "")}}{{end}}
        <input type="file" name="attach" accept="image/*,video/mp4,video/webm" multiple>
        <button>Reply</button>
      </div>
    </form>
  </details>
  {{end}}
</article>
{{end}}
{{template "pager" .}}
<section class="threadreply">
<h2>Reply to the thread</h2>
<form class="post" id="replyform" data-thread="{{$t.ID}}" method="post" action="/t/{{$t.ID}}/reply" enctype="multipart/form-data">
  <input type="hidden" name="op" value="{{opid}}">
  <input type="hidden" name="parent" value="">
  <textarea name="body" placeholder="Markdown"></textarea>
  <div class="row">
    {{template "kinds" (kinds true "")}}
    <label><input type="checkbox" name="urgent"> urgent</label>
    <input type="file" name="attach" accept="image/*,video/mp4,video/webm" multiple>
    <button>Post</button>
  </div>
</form>
</section>
{{template "foot" .}}{{end}}

{{define "feed"}}{{template "head" .}}
<div class="feedhead">
<h1>All posts</h1>
<a class="button quiet" href="/posts" title="Show the newest posts">↻ Refresh</a>
</div>
<p class="sub">Every board, newest first.{{if .Data.Older}} <a href="/posts">Back to the newest</a>.{{end}}</p>
{{range .Data.Posts}}
<article class="post feedpost{{if .Unread}} unread{{end}}" id="{{.Post.ID}}">
  <div class="feedwhere"><a class="tag" href="/b/{{.Thread.Board}}">{{.Thread.Board}}</a> <a class="feedthread" href="/t/{{.Thread.ID}}?post={{.Post.ID}}#{{.Post.ID}}">{{.Thread.Title}}</a></div>
  <header>
    <span class="author">{{author .Post.Author}}</span>
    {{if .Post.Remote}}<span class="badge">from site {{.Post.Site}}</span>{{end}}
    {{if .Post.Kind}}<span class="badge kind">{{.Post.Kind}}</span>{{end}}
    {{if .Post.Urgent}}<span class="badge urgent">urgent</span>{{end}}
    {{if .Unread}}<span class="badge unread">new</span>{{end}}
    <span>{{when .Post.CreatedAt}}{{if not .Post.EditedAt.IsZero}} · edited{{end}}</span>
    <button type="button" class="copy" data-copy="thread {{.Thread.ID}} post {{.Post.ID}}" title="Copy the thread and post IDs">copy IDs</button>
  </header>
  <div class="body clip">{{render .Post.Body .Post.Attachments}}</div>
  <a class="more" href="/t/{{.Thread.ID}}?post={{.Post.ID}}#{{.Post.ID}}">Open in thread →</a>
</article>
{{else}}<p class="empty">No posts yet.</p>
{{end}}
{{if .Data.Next}}<nav class="pager"><a href="/posts?before={{.Data.Next}}">Older posts →</a></nav>{{end}}
{{template "foot" .}}{{end}}

{{define "kinds"}}<div class="kinds" role="radiogroup" aria-label="Kind of post">
  {{range .Choices}}<label class="kind{{if .Value}} kind-{{.Value}}{{end}}" title="{{.Hint}}"><input type="radio" name="kind" value="{{.Value}}"{{if eq .Value $.Default}} checked{{end}}><span>{{.Label}}</span></label>{{end}}
</div>{{end}}

{{define "pager"}}{{if .Data.Pages}}<nav class="pager">Pages {{range .Data.Pages}}{{if eq . $.Data.Page}}<span class="here">{{.}}</span>{{else}}<a href="?page={{.}}">{{.}}</a>{{end}} {{end}}</nav>{{end}}{{end}}

{{define "held"}}{{template "head" .}}
<h1>Held media</h1>
<p class="sub">Attachments a check stopped. Releasing one lets it past only the check that held it; it is still re-encoded.</p>
{{if .Data}}
<ul class="list">
{{range .Data}}
  <li>
    <span>{{.Name}}</span>
    <span class="sub">{{.Reason}}</span>
    <span class="meta">{{ago .CreatedAt}}
      <form class="inline" method="post" action="/held/{{.Ref}}/release"><button class="quiet">Release</button></form>
      <form class="inline" method="post" action="/held/{{.Ref}}/drop"><button class="quiet">Drop</button></form>
    </span>
  </li>
{{end}}
</ul>
{{else}}<p class="empty">Nothing is held.</p>{{end}}
{{template "foot" .}}{{end}}
`
