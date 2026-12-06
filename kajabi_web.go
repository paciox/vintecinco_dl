package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"html"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	cdpruntime "github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
)

type kajabiWebSession struct {
	ctx    context.Context
	close  func()
	origin string
}

type kajabiWebLink struct{ URL, Title, Image string }

type kajabiWebPage struct {
	URL, Title, HTML                    string
	HasLoginForm, HasPlayer, HasLibrary bool
	Links, Videos, Files                []kajabiWebLink
}

func kajabiSiteURL(input string) (string, bool) {
	raw := strings.TrimSpace(input)
	if strings.ContainsAny(raw, "@ \t\r\n") || !strings.Contains(raw, ".") {
		return "", false
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Scheme != "https" {
		return "", false
	}
	return "https://" + u.Host, true
}

func (a *App) closeKajabiBrowser() {
	if a.kajabi.web != nil {
		a.kajabi.web.close()
	}
}

func (a *App) kajabiWebLogin(origin string) map[string]interface{} {
	fail := func(err string) map[string]interface{} { return map[string]interface{}{"success": false, "error": err} }
	if !a.kajabiLoginMu.TryLock() {
		return fail("Kajabi sign-in is already open in Chrome.")
	}
	defer a.kajabiLoginMu.Unlock()
	root := a.ctx
	if root == nil {
		root = context.Background()
	}
	alloc, closeAlloc := chromedp.NewExecAllocator(root, chromedp.Flag("headless", false),
		chromedp.NoFirstRun, chromedp.NoDefaultBrowserCheck, chromedp.WindowSize(1100, 800))
	ctx, closeTab := chromedp.NewContext(alloc)
	session := &kajabiWebSession{ctx: ctx, origin: origin, close: func() { closeTab(); closeAlloc() }}
	keep := false
	defer func() {
		if !keep {
			session.close()
		}
	}()
	if err := chromedp.Run(ctx); err != nil {
		return fail("Could not start Chrome for Kajabi.")
	}
	if err := session.navigate(origin + "/library"); err != nil {
		return fail(err.Error())
	}

	wait, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		var page kajabiWebPage
		if err := chromedp.Run(wait, chromedp.Evaluate(kajabiReadPage, &page)); err == nil &&
			session.pagePath(page.URL) == "/library" && !page.HasLoginForm && page.HasLibrary {
			courses := session.library(page)
			if len(courses) == 0 {
				return fail("Kajabi Library opened, but no accessible course links were found.")
			}
			a.closeKajabiBrowser()
			a.kajabi = KajabiState{web: session, courses: courses}
			keep = true
			return map[string]interface{}{"success": true}
		}
		select {
		case <-wait.Done():
			return fail("Kajabi sign-in was not completed. Sign in on the course website and open its Library.")
		case <-ticker.C:
		}
	}
}

func (s *kajabiWebSession) pagePath(address string) string {
	u, err := url.Parse(address)
	if err != nil || u.Scheme+"://"+u.Host != s.origin {
		return ""
	}
	return strings.TrimRight(u.Path, "/")
}

func (s *kajabiWebSession) navigate(address string) error {
	if s.pagePath(address) == "" {
		return fmt.Errorf("Kajabi link leaves the course website")
	}
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	response, err := chromedp.RunResponse(ctx, chromedp.Navigate(address))
	if err != nil {
		return fmt.Errorf("could not load the Kajabi page in Chrome")
	}
	if response != nil && response.Status >= 400 {
		return fmt.Errorf("Kajabi website returned HTTP %d in Chrome", response.Status)
	}
	return nil
}

func (s *kajabiWebSession) read(address string) (kajabiWebPage, error) {
	var p kajabiWebPage
	if err := s.navigate(address); err != nil {
		return p, err
	}
	ctx, cancel := context.WithTimeout(s.ctx, 20*time.Second)
	defer cancel()
	if err := chromedp.Run(ctx, chromedp.Evaluate(kajabiReadPage, &p)); err != nil {
		return p, fmt.Errorf("could not read the Kajabi page")
	}
	if s.pagePath(p.URL) == "" || p.HasLoginForm || s.pagePath(p.URL) == "/login" {
		return p, fmt.Errorf("Kajabi requires sign-in or access to this page")
	}
	return p, nil
}

func (s *kajabiWebSession) library(page kajabiWebPage) []KajabiCourse {
	var courses []KajabiCourse
	seen := map[string]bool{}
	for _, link := range page.Links {
		path := s.pagePath(link.URL)
		parts := strings.Split(strings.Trim(path, "/"), "/")
		if len(parts) != 2 || parts[0] != "products" || seen[path] {
			continue
		}
		name := strings.TrimSpace(link.Title)
		if name == "" {
			continue
		}
		seen[path] = true
		courses = append(courses, KajabiCourse{ID: parts[1], Name: name, ImageURL: link.Image, FolderName: sanitizeFilename(name), WebURL: s.origin + path})
	}
	return courses
}

const kajabiReadPage = `(() => {
 const collect = (nodes, f) => Array.from(nodes, f).filter(Boolean);
 const absolute = (value) => {
   try {
     const u = new URL(value, document.baseURI);
     return value && (u.protocol === 'https:' || u.protocol === 'http:') ? u.href : '';
   } catch { return ''; }
 };
 const link = (a) => ({URL:a.href, Title:(a.querySelector('h2,h3,h4')?.textContent || a.innerText || a.getAttribute('aria-label') || a.querySelector('img')?.alt || '').trim().replace(/\s+/g,' '), Image:a.querySelector('img')?.src || ''});
 const media = document.querySelectorAll('video[src], video source[src], iframe[src], wistia-player[media-id], [class*="wistia_async_"]');
 const videos = collect(media, el => {
   const id = el.getAttribute('media-id') || el.className?.toString().match(/\bwistia_async_([a-z0-9]+)/i)?.[1];
   const u = id && /^[a-z0-9]+$/i.test(id) ? 'https://fast.wistia.net/embed/iframe/'+id : absolute(el.currentSrc || el.getAttribute('src'));
   if (!u) return null;
   if (el.tagName === 'IFRAME') {
     const host = new URL(u).hostname;
     if (!/(^|\.)(wistia\.(com|net)|vimeo\.com|youtube(-nocookie)?\.com)$/.test(host)) return null;
   }
   return {URL:u,Title:el.getAttribute('title')||''};
 });
 const content = document.querySelector('.post__body, .post-body, .post-content, [data-testid="lesson-content"], article .content, main article');
 const source = content?.cloneNode(true);
 if (source) {
    source.querySelectorAll('script,iframe,object,embed,form,style,link,svg,meta,base').forEach(x=>x.remove());
    source.querySelectorAll('*').forEach(x=>Array.from(x.attributes).forEach(a=>{
      if (/^on/i.test(a.name) || a.name==='srcdoc') x.removeAttribute(a.name);
      if (['href','src'].includes(a.name)) { const u=absolute(a.value); if(u)x.setAttribute(a.name,u);else x.removeAttribute(a.name); }
    }));
 }
 const audio = collect(document.querySelectorAll('audio[src], audio source[src]'), el=>{
   const url = absolute(el.currentSrc || el.getAttribute('src'));
   return url ? {URL:url,Title:el.getAttribute('title')||'Audio'} : null;
 });
 const files = collect(document.querySelectorAll('a[href]'), a=>{
   const url = absolute(a.getAttribute('href'));
   if(!url) return null;
   if (!a.hasAttribute('download') && !/\.(pdf|docx?|pptx?|xlsx?|zip|epub|mp3|wav|png|jpe?g)(?:$|[?#])/i.test(url) && !/\/downloads?\//i.test(new URL(url).pathname)) return null;
   if (!a.hasAttribute('download') && !a.closest('main, article, .post, .post__body, .post-body, .post-content, [class*="download"]')) return null;
   return {URL:url,Title:(a.getAttribute('download')||a.innerText||a.getAttribute('aria-label')||'').trim()};
 });
 return {URL:location.href,Title:(document.querySelector('main h1, .post__title, .post-title, h1')?.textContent || document.title).trim(),
    HTML:source?.innerHTML.trim()||'',HasLoginForm:!!document.querySelector('input[type="password"]'),
    HasLibrary:!!document.querySelector('h1,h2,main, a[href*="/products/"]'),
    HasPlayer:!!document.querySelector('video,wistia-player,.wistia_embed,[class*="wistia_async_"]'),
    Links:collect(document.querySelectorAll('a[href]'),link), Videos:videos, Files:files.concat(audio)};
})()`

func (a *App) kajabiWebDownload(index int, course KajabiCourse) bool {
	s := a.kajabi.web
	fail := func(message string) bool {
		a.emit("dl_error", map[string]interface{}{"index": index, "message": message})
		return false
	}
	cancelled := func() bool { a.emit("dl_cancelled", map[string]interface{}{"index": index}); return false }
	root := s.pagePath(course.WebURL)
	dir := filepath.Join(a.platformDir(), course.FolderName)
	var lessons []kajabiWebLink
	planned := map[string]bool{}
	queue := []string{course.WebURL}
	seen := map[string]bool{root: true}
	for i := 0; i < len(queue); i++ {
		if a.cancel.Load() {
			return cancelled()
		}
		if i >= 500 {
			return fail("Kajabi returned too many category pages to verify.")
		}
		page, err := s.read(queue[i])
		if err != nil {
			return fail(err.Error())
		}
		for _, link := range page.Links {
			p := s.pagePath(link.URL)
			if !strings.HasPrefix(p, root+"/") {
				continue
			}
			parts := strings.Split(strings.TrimPrefix(p, root+"/"), "/")
			lesson := (len(parts) == 4 && parts[0] == "categories" && parts[2] == "posts") || (len(parts) == 2 && parts[0] == "posts")
			category := len(parts) == 2 && parts[0] == "categories"
			if lesson && !planned[p] {
				planned[p] = true
				link.URL = s.origin + p
				lessons = append(lessons, link)
			}
			if category && !seen[p] {
				seen[p] = true
				queue = append(queue, s.origin+p)
			}
		}
	}
	if len(lessons) == 0 {
		return fail("No accessible Kajabi lesson links were found in this product.")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fail("Could not create the Kajabi backup folder.")
	}
	marker := filepath.Join(dir, ".complete")
	if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
		return fail("Could not update the Kajabi backup status.")
	}
	a.emit("dl_started", map[string]interface{}{"index": index, "folder": dir})
	var failures []string
	for i, lesson := range lessons {
		if a.cancel.Load() {
			return cancelled()
		}
		a.emit("dl_progress", map[string]interface{}{"index": index, "current": i + 1, "total": len(lessons), "filename": lesson.Title, "percent": 0})
		if err := a.kajabiWebDownloadLesson(s, dir, i+1, lesson); err != nil {
			failures = append(failures, lesson.Title+": "+err.Error())
		}
	}
	if a.cancel.Load() {
		return cancelled()
	}
	if len(failures) > 0 {
		err := os.WriteFile(filepath.Join(dir, "kajabi-incomplete.txt"), []byte(strings.Join(failures, "\n")+"\n"), 0644)
		if err == nil {
			return fail(fmt.Sprintf("%d Kajabi lessons incomplete. See kajabi-incomplete.txt.", len(failures)))
		}
		return fail(fmt.Sprintf("%d Kajabi lessons incomplete. %s", len(failures), failures[0]))
	}
	if err := os.WriteFile(marker, []byte("done"), 0644); err != nil {
		return fail("Could not save the Kajabi backup status.")
	}
	_ = os.Remove(filepath.Join(dir, "kajabi-incomplete.txt"))
	a.emit("dl_complete", map[string]interface{}{"index": index, "folder": dir})
	return true
}

func (a *App) kajabiWebDownloadLesson(s *kajabiWebSession, root string, number int, lesson kajabiWebLink) error {
	p, err := s.read(lesson.URL)
	if err != nil {
		return err
	}
	if s.pagePath(p.URL) != s.pagePath(lesson.URL) {
		return fmt.Errorf("the course website redirected to another page")
	}
	if p.HTML == "" && len(p.Videos) == 0 && len(p.Files) == 0 {
		return fmt.Errorf("no lesson content was recognized")
	}
	title := p.Title
	if title == "" {
		title = lesson.Title
	}
	if title == "" {
		title = "Lesson"
	}
	dir := filepath.Join(root, fmt.Sprintf("%02d - %s", number, strings.TrimRight(sanitizeFilename(title), " .")))
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	var links strings.Builder
	seen := map[string]bool{}
	var issues []string
	for i, file := range p.Files {
		if seen[file.URL] {
			continue
		}
		seen[file.URL] = true
		name := file.Title
		if u, err := url.Parse(file.URL); err == nil && (name == "" || filepath.Ext(name) == "") {
			if leaf := filepath.Base(u.Path); filepath.Ext(leaf) != "" {
				name = leaf
			}
		}
		if name == "" {
			name = "Attachment"
		}
		name = fmt.Sprintf("%02d - %s", i+1, strings.TrimRight(sanitizeFilename(name), " ."))
		dest := filepath.Join(dir, name)
		if !skoolHasFile(dest, 0) {
			if err := a.kajabiWebFile(s, file.URL, dest, p.URL); err != nil {
				issues = append(issues, err.Error())
				continue
			}
		}
		links.WriteString("<li>" + skoolLink(name, name) + "</li>")
	}
	seen = map[string]bool{}
	for i, video := range p.Videos {
		if seen[video.URL] {
			continue
		}
		seen[video.URL] = true
		stem := fmt.Sprintf("Video %02d", i+1)
		dest := filepath.Join(dir, stem+".mp4")
		if !thinkificIsMP4(dest) {
			work, err := os.MkdirTemp(dir, ".kajabi-video-")
			if err != nil {
				return err
			}
			defer os.RemoveAll(work)
			if err := a.runYtdlpWithIdleTimeout(filepath.Join(work, "video.%(ext)s"), video.URL, nil, 2*time.Minute, "--no-playlist", "--referer", p.URL, "--remux-video", "mp4"); err != nil {
				issues = append(issues, "video download failed: "+skoolVideoFailure(err))
				continue
			}
			staged := filepath.Join(work, "video.mp4")
			if !thinkificIsMP4(staged) || os.Rename(staged, dest) != nil {
				issues = append(issues, "video did not produce a valid MP4")
				continue
			}
		}
		links.WriteString("<li>" + skoolLink(stem+".mp4", stem) + "</li>")
	}
	if p.HasPlayer && len(p.Videos) == 0 {
		issues = append(issues, "video player found without a supported playback URL")
	}
	body := "<!doctype html><meta charset=\"utf-8\"><h1>" + html.EscapeString(title) + "</h1><p>" + skoolLink(p.URL, "Open lesson on Kajabi") + "</p>" + p.HTML + "<ul>" + links.String() + "</ul>"
	if err := skoolWrite(filepath.Join(dir, "description.html"), []byte(body)); err != nil {
		return err
	}
	if len(issues) > 0 {
		return fmt.Errorf("%s", strings.Join(issues, ", "))
	}
	return nil
}

func (a *App) kajabiWebFile(s *kajabiWebSession, address, dest, referer string) error {
	if s.pagePath(address) == "" {
		return a.downloadToFile(address, dest, map[string]string{"Referer": referer}, nil)
	}
	ctx, cancel := context.WithTimeout(s.ctx, 50*time.Second)
	defer cancel()
	var response struct {
		Status int
		Data   string
	}
	script := fmt.Sprintf(`(async()=>{
  const r=await fetch(%q,{credentials:"same-origin",signal:AbortSignal.timeout(42000)});
  if(!r.ok||r.headers.get("content-type")?.includes("text/html"))return {status:r.ok?403:r.status};
  const reader=r.body.getReader(), chunks=[];
  let size=0;
  while(true){const {done,value}=await reader.read();if(done)break;size+=value.length;
    if(size>32*1024*1024){await reader.cancel();return {status:413}};chunks.push(value)}
  let binary="";for(const chunk of chunks){for(let pos=0;pos<chunk.length;pos+=16384)binary+=String.fromCharCode(...chunk.subarray(pos,pos+16384))}
  return {status:r.status,data:btoa(binary)};
 })()`, address)
	err := chromedp.Run(ctx, chromedp.Evaluate(script, &response, func(p *cdpruntime.EvaluateParams) *cdpruntime.EvaluateParams { return p.WithAwaitPromise(true) }))
	if err != nil {
		return fmt.Errorf("could not fetch a protected Kajabi attachment in Chrome")
	}
	if response.Status == 413 {
		return fmt.Errorf("protected Kajabi attachment exceeds 32 MiB")
	}
	if response.Status != 200 {
		return fmt.Errorf("Kajabi attachment returned HTTP %d", response.Status)
	}
	data, err := base64.StdEncoding.DecodeString(response.Data)
	if err != nil || len(data) == 0 {
		return fmt.Errorf("Kajabi returned an empty attachment")
	}
	return skoolWrite(dest, data)
}
