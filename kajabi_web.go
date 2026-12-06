package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	cdpruntime "github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
)

type kajabiWebSession struct {
	ctx    context.Context
	close  func()
	origin string
}

type kajabiWebLink struct{ URL, Title, Image, AttachmentExt string }

type kajabiWebPage struct {
	URL, CanonicalURL, Title, HTML      string
	HasLoginForm, HasPlayer, HasLibrary bool
	Links, Outline, Videos, Files       []kajabiWebLink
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

func kajabiBrowserRoot() (string, error) {
	config, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(config, "vintecinco_dl", "kajabi"), nil
}

func kajabiBrowserProfile(root, origin string) string {
	return filepath.Join(root, fmt.Sprintf("chrome-%x", sha256.Sum256([]byte(origin))))
}

func kajabiRememberedSite() string {
	root, err := kajabiBrowserRoot()
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(root, "last-site.txt"))
	if err != nil {
		return ""
	}
	origin, _ := kajabiSiteURL(string(data))
	return origin
}

func kajabiRemoveBrowserProfile(root, origin string) error {
	profile := kajabiBrowserProfile(root, origin)
	resolved, err := filepath.EvalSymlinks(profile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	parent, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	if rel, err := filepath.Rel(parent, resolved); err != nil || rel != filepath.Base(profile) {
		return fmt.Errorf("Kajabi browser profile is outside its expected location")
	}
	return os.RemoveAll(profile)
}

func (a *App) kajabiWebLogin(origin string, restore bool) map[string]interface{} {
	fail := func(err string) map[string]interface{} { return map[string]interface{}{"success": false, "error": err} }
	if !a.kajabiLoginMu.TryLock() {
		return fail("Kajabi sign-in is already open in Chrome.")
	}
	defer a.kajabiLoginMu.Unlock()
	if session := a.kajabi.web; session != nil && session.origin == origin && session.ctx.Err() == nil {
		return map[string]interface{}{"success": true}
	}
	profileRoot, err := kajabiBrowserRoot()
	if err != nil {
		return fail("Could not find the Kajabi browser profile location.")
	}
	profile := kajabiBrowserProfile(profileRoot, origin)
	if restore {
		if info, err := os.Stat(profile); err != nil || !info.IsDir() {
			return fail("No saved Kajabi session.")
		}
	}
	if err := os.MkdirAll(profile, 0700); err != nil {
		return fail("Could not create the Kajabi browser profile.")
	}
	a.closeKajabiBrowser()
	a.kajabi = KajabiState{}
	root := a.ctx
	if root == nil {
		root = context.Background()
	}
	alloc, closeAlloc := chromedp.NewExecAllocator(root, chromedp.Flag("headless", false),
		chromedp.NoFirstRun, chromedp.NoDefaultBrowserCheck, chromedp.WindowSize(1100, 800),
		chromedp.UserDataDir(profile), chromedp.Flag("restore-last-session", true))
	ctx, closeTab := chromedp.NewContext(alloc)
	var closeOnce sync.Once
	session := &kajabiWebSession{ctx: ctx, origin: origin, close: func() {
		closeOnce.Do(func() {
			if ctx.Err() == nil && chromedp.FromContext(ctx).Browser != nil {
				closing, cancel := context.WithTimeout(ctx, 5*time.Second)
				_ = chromedp.Cancel(closing)
				cancel()
			}
			closeTab()
			closeAlloc()
		})
	}}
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

	loginTimeout := 5 * time.Minute
	if restore {
		loginTimeout = 5 * time.Second
	}
	wait, cancel := context.WithTimeout(ctx, loginTimeout)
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
			if err := skoolWrite(filepath.Join(profileRoot, "last-site.txt"), []byte(origin)); err != nil {
				return fail("Could not remember the Kajabi website.")
			}
			a.kajabi = KajabiState{web: session, courses: courses}
			keep = true
			return map[string]interface{}{"success": true}
		}
		select {
		case <-wait.Done():
			if restore {
				return fail("The Kajabi session expired. Sign in again in Chrome.")
			}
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

// Kajabi themes sometimes render absolute syllabus links using the site's
// canonical custom domain while the member is signed in on mykajabi.com.
func (s *kajabiWebSession) courseLinkPath(page kajabiWebPage, address string) string {
	if path := s.pagePath(address); path != "" {
		return path
	}
	canonical, err := url.Parse(page.CanonicalURL)
	if err != nil || canonical.Scheme != "https" || canonical.Host == "" || canonical.User != nil || !strings.HasPrefix(canonical.Path, "/products/") {
		return ""
	}
	link, err := url.Parse(address)
	if err != nil || link.Scheme != canonical.Scheme || link.Host != canonical.Host || link.User != nil || !strings.HasPrefix(link.Path, "/products/") {
		return ""
	}
	return strings.TrimRight(link.Path, "/")
}

// Some Kajabi product pages use a numeric ID while their syllabus uses a slug.
// Only adopt a different product path if all syllabus lessons agree on it.
func (s *kajabiWebSession) syllabusRoot(root string, page kajabiWebPage) string {
	if id := strings.TrimPrefix(root, "/products/"); id == "" || strings.Trim(id, "0123456789") != "" {
		return root
	}
	var syllabusRoot string
	for _, link := range page.Outline {
		path := s.courseLinkPath(page, link.URL)
		product, rest, ok := strings.Cut(strings.TrimPrefix(path, "/products/"), "/")
		if !ok || !strings.HasPrefix(path, "/products/") || product == "" ||
			(!strings.HasPrefix(rest, "posts/") && !(strings.HasPrefix(rest, "categories/") && strings.Contains(rest, "/posts/"))) {
			continue
		}
		candidate := "/products/" + product
		if syllabusRoot != "" && syllabusRoot != candidate {
			return root
		}
		syllabusRoot = candidate
	}
	if syllabusRoot != "" {
		return syllabusRoot
	}
	return root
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
 const videoLinks = collect(media, el => {
   const id = el.getAttribute('media-id') || el.className?.toString().match(/\bwistia_async_([a-z0-9]+)/i)?.[1];
   const u = id && /^[a-z0-9]+$/i.test(id) ? 'https://fast.wistia.net/embed/iframe/'+id : absolute(el.currentSrc || el.getAttribute('src'));
   if (!u) return null;
   if (el.tagName === 'IFRAME') {
     const host = new URL(u).hostname;
     if (!/(^|\.)(wistia\.(com|net)|vimeo\.com|youtube(-nocookie)?\.com)$/.test(host)) return null;
   }
   return {URL:u,Title:el.getAttribute('title')||''};
 });
 const wistiaID = (address, pattern) => {
   const u = new URL(address);
   return /(^|\.)wistia\.(com|net)$/.test(u.hostname) ? u.pathname.match(pattern)?.[1] : undefined;
 };
 // A loaded Wistia player may expose both an embed and its HLS playlist.
 const embeds = new Set(videoLinks.map(v => wistiaID(v.URL, /^\/embed\/iframe\/([a-z0-9]+)$/i)).filter(Boolean));
 const videos = videoLinks.filter(v => !embeds.has(wistiaID(v.URL, /^\/embed\/medias\/([a-z0-9]+)\.m3u8$/i)));
 const content = document.querySelector('.post__body, .post-body, .post-content, [data-testid="lesson-content"], article .content, main article')
   || document.querySelector('.section--product .panel__block[kjb-settings-id^="sections_post_body_"]');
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
   if (!a.hasAttribute('download') && !content?.contains(a) && !a.closest('main, article, .post, .post__body, .post-body, .post-content, [class*="download"]')) return null;
   const title = (a.getAttribute('download')||a.innerText||a.getAttribute('aria-label')||'').trim();
   const attachment = new URL(url);
   // Kajabi's download menu can use the site's custom domain while the member
   // is signed in on mykajabi.com. Use the same site's route in this session.
   if (a.closest('.downloads-dropdown') && /^\/courses\/downloads\/\d+(?:\/[^/]+)?\/?$/.test(attachment.pathname)) {
     const ext = attachment.pathname.match(/[-.](pdf|docx?|pptx?|xlsx?|zip|epub|mp3|wav|png|jpe?g)\/?$/i)?.[1];
     return {URL:location.origin+attachment.pathname+attachment.search,Title:title,AttachmentExt:ext?'.'+ext.toLowerCase():''};
   }
   return {URL:url,Title:title};
 });
 return {URL:location.href,CanonicalURL:document.head.querySelector('link[rel="canonical"]')?.href||'',Title:(document.querySelector('main h1, .post__title, .post-title, h1')?.textContent || document.title).trim(),
    HTML:source?.innerHTML.trim()||'',HasLoginForm:!!document.querySelector('input[type="password"]'),
    HasLibrary:!!document.querySelector('h1,h2,main, a[href*="/products/"]'),
    HasPlayer:!!document.querySelector('video,wistia-player,.wistia_embed,[class*="wistia_async_"]'),
    Links:collect(document.querySelectorAll('a[href]'),link),
    Outline:collect(document.querySelectorAll('.syllabus__item a[href*="/posts/"]'),link), Videos:videos, Files:files.concat(audio)};
})()`

func (a *App) kajabiWebDownload(index int, course KajabiCourse) bool {
	s := a.kajabi.web
	dir := filepath.Join(a.platformDir(), course.FolderName)
	report := filepath.Join(dir, "kajabi-incomplete.txt")
	a.emit("dl_started", map[string]interface{}{"index": index, "folder": dir, "preparing": true})
	fail := func(message string) bool {
		a.emit("dl_error", map[string]interface{}{"index": index, "message": message, "partial": courseDownloadStatus(dir) == "partial"})
		return false
	}
	scanFailed := func(message string) bool {
		if !skoolHasFile(report, 0) {
			_ = skoolWrite(report, []byte(message+"\n"))
		}
		return fail(message)
	}
	cancelled := func() bool { a.emit("dl_cancelled", map[string]interface{}{"index": index}); return false }
	root := s.pagePath(course.WebURL)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fail(fmt.Sprintf("Could not create the Kajabi backup folder: %v", err))
	}
	var lessons []kajabiWebLink
	planned := map[string]bool{}
	queue := []string{course.WebURL}
	seen := map[string]bool{root: true}
	var outlineLinks int
	for i := 0; i < len(queue); i++ {
		if a.cancel.Load() {
			return cancelled()
		}
		if i >= 500 {
			return scanFailed("Kajabi returned too many category pages to verify.")
		}
		page, err := s.read(queue[i])
		if err != nil {
			return scanFailed(fmt.Sprintf("Could not read the Kajabi course outline (%s): %v", s.pagePath(queue[i]), err))
		}
		links := page.Links
		if i == 0 {
			outlineLinks = len(page.Outline)
			if syllabusRoot := s.syllabusRoot(root, page); syllabusRoot != root {
				root = syllabusRoot
				// Use syllabus order so the Resume Course link cannot move a lesson.
				links = page.Outline
			}
		}
		for _, link := range links {
			p := s.courseLinkPath(page, link.URL)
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
		return scanFailed(fmt.Sprintf("No accessible Kajabi lesson links were found for %s (%d syllabus links detected).", root, outlineLinks))
	}
	marker := filepath.Join(dir, ".complete")
	if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
		return fail("Could not update the Kajabi backup status.")
	}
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
		err := os.WriteFile(report, []byte(strings.Join(failures, "\n")+"\n"), 0644)
		if err == nil {
			return fail(fmt.Sprintf("%d Kajabi lessons incomplete. See kajabi-incomplete.txt.", len(failures)))
		}
		return fail(fmt.Sprintf("%d Kajabi lessons incomplete. %s", len(failures), failures[0]))
	}
	if err := os.WriteFile(marker, []byte("done"), 0644); err != nil {
		return fail("Could not save the Kajabi backup status.")
	}
	_ = os.Remove(report)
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
		// Keep the original filename when resuming an existing export.
		if file.AttachmentExt != "" && !strings.EqualFold(filepath.Ext(name), file.AttachmentExt) && !skoolHasFile(dest, 0) {
			name += file.AttachmentExt
			dest = filepath.Join(dir, name)
		}
		if !skoolHasFile(dest, 0) {
			if err := a.kajabiWebFile(s, file.URL, dest, p.URL); err != nil {
				issues = append(issues, fmt.Sprintf("%s: %v", name, err))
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
		Status   int
		HTMLPage bool
		Data     string
	}
	script := fmt.Sprintf(`(async()=>{
  const r=await fetch(%q,{credentials:"same-origin",signal:AbortSignal.timeout(42000)});
  if(!r.ok)return {status:r.status};
  if(r.headers.get("content-type")?.includes("text/html"))return {status:r.status,htmlPage:true};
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
	if response.HTMLPage {
		return fmt.Errorf("Kajabi returned a web page instead of the attachment")
	}
	data, err := base64.StdEncoding.DecodeString(response.Data)
	if err != nil || len(data) == 0 {
		return fmt.Errorf("Kajabi returned an empty attachment")
	}
	return skoolWrite(dest, data)
}
