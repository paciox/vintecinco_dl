package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/storage"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
)

// ── Types ──────────────────────────────────────────────────────────────────

// ThinkificState holds session cookies, detected base URL, and cached course list.
type ThinkificState struct {
	cookies        string
	baseURL        string // e.g. "https://mysite.thinkific.com"
	courses        []ThinkificCourse
	libraryCourses []ThinkificCourse // rendered learner courses collected during login
}

// ThinkificCourse represents a single enrolled course.
type ThinkificCourse struct {
	Slug       string
	Name       string
	ImageURL   string
	FolderName string
}

// Pre-compiled regexes used inside thinkific functions.
var (
	thinkificBaseURLRe   = regexp.MustCompile(`(https?://[^/]+).*`) // strips path from URL
	thinkificPathRe      = regexp.MustCompile(`https?://[^/]+(.*)`) // captures path portion
	thinkificOGImageRe1  = regexp.MustCompile(`(?i)property=["']og:image["']\s+content=["']([^"']+)["']`)
	thinkificOGImageRe2  = regexp.MustCompile(`(?i)content=["']([^"']+)["']\s+property=["']og:image["']`)
	thinkificOGImageRe3  = regexp.MustCompile(`(?i)<meta[^>]+og:image[^>]+content=["']([^"']+)["']`)
	thinkificCoverOGRe   = regexp.MustCompile(`property=["']og:image["']\s+content=["']([^"']+)["']`)
	thinkificPlayerEmbRe = regexp.MustCompile(`player\.thinkific\.com/embed/([a-f0-9-]+)`)
	thinkificMp4Re       = regexp.MustCompile(`https?://[^\s"']+\.mp4`)
)

// ── Login via Browser (chromedp) ────────────────────────────────────────────

// thinkificLogin opens Chrome via chromedp, navigates to the Thinkific login page,
// waits for the user to authenticate, then captures cookies automatically —
// exactly mirroring the Python Selenium browser_login() flow.
//
// The "email" field receives the site URL. You can pass:
//   - Just the domain: "mysite.thinkific.com"  → opens /users/sign_in
//   - Full login URL:  "mysite.thinkific.com/users/sign_in" (or any custom login path)
//   - With scheme:     "https://mysite.thinkific.com/my/login"
//
// The "password" field is ignored (login happens interactively in the browser).
func (a *App) thinkificLogin(siteURL, _ string) map[string]interface{} {
	rawURL := strings.TrimSpace(siteURL)
	if rawURL == "" {
		return map[string]interface{}{
			"success": false,
			"error":   "Enter your Thinkific site URL (e.g. mysite.thinkific.com).",
		}
	}

	// Extract the base URL (scheme + host only) for API calls later.
	baseURL := thinkificNormaliseURL(rawURL)

	// Determine the sign-in URL.
	// If the user supplied a path (anything after the host), use the full URL as-is.
	// Otherwise fall back to the default Thinkific login path.
	signInURL := thinkificExtractSignInURL(rawURL, baseURL)

	// ── Build Chrome allocator ─────────────────────────────────────────────
	// Use a dedicated, isolated profile for the downloader so we never
	// conflict with the user's existing Chrome session (which causes a second
	// window to open with all their restored tabs).
	headlessOff := chromedp.Flag("headless", false)

	// Try to find chrome.exe explicitly on Windows
	var chromeBin chromedp.ExecAllocatorOption
	for _, candidate := range []string{
		filepath.Join(os.Getenv("PROGRAMFILES"), "Google", "Chrome", "Application", "chrome.exe"),
		filepath.Join(os.Getenv("PROGRAMFILES(X86)"), "Google", "Chrome", "Application", "chrome.exe"),
		filepath.Join(os.Getenv("LOCALAPPDATA"), "Google", "Chrome", "Application", "chrome.exe"),
	} {
		if _, err := os.Stat(candidate); err == nil {
			chromeBin = chromedp.ExecPath(candidate)
			break
		}
	}

	// Dedicated profile dir — persistent so cookies survive between runs,
	// but fully separate from the user's real Chrome profile.
	profileDir := filepath.Join(os.Getenv("LOCALAPPDATA"), "vintecinco_dl", "chrome-profile")
	_ = os.MkdirAll(profileDir, 0755)

	opts := []chromedp.ExecAllocatorOption{
		headlessOff,
		chromedp.NoFirstRun,
		chromedp.NoDefaultBrowserCheck,
		chromedp.UserDataDir(profileDir),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.Flag("exclude-switches", "enable-automation"),
		chromedp.Flag("no-default-browser-check", true),
		chromedp.Flag("restore-last-session", false),
		chromedp.Flag("disable-session-crashed-bubble", true),
		chromedp.WindowSize(1100, 800),
	}
	if chromeBin != nil {
		opts = append(opts, chromeBin)
	}

	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.Background(), opts...)
	ctx, cancelCtx := chromedp.NewContext(allocCtx)

	if err := chromedp.Run(ctx, chromedp.Navigate(signInURL)); err != nil {
		cancelCtx()
		cancelAlloc()
		return map[string]interface{}{
			"success": false,
			"error":   "Could not open Chrome. Make sure it is installed: " + err.Error(),
		}
	}

	// Close any extra tabs Chrome may have opened (e.g. an initial about:blank).
	_ = chromedp.Run(ctx, chromedp.ActionFunc(func(ctx context.Context) error {
		tgts, err := chromedp.Targets(ctx)
		if err != nil {
			return nil // non-fatal
		}
		current := chromedp.FromContext(ctx)
		if current == nil || current.Target == nil {
			return nil
		}
		currentID := current.Target.TargetID
		for _, t := range tgts {
			if t.Type == "page" && t.TargetID != currentID {
				_ = target.CloseTarget(t.TargetID).Do(ctx)
			}
		}
		return nil
	}))

	defer func() {
		cancelCtx()
		cancelAlloc()
	}()

	// ── Poll until authenticated ───────────────────────────────────────────
	// Auth is confirmed when the session/remember cookies exist AND
	// the user has navigated away from the sign_in page.
	authCookieNames := map[string]bool{
		"remember_user_token": true,
		"_thinkific_session":  true,
	}

	const timeout = 5 * time.Minute
	const pollInterval = 1500 * time.Millisecond
	deadline := time.Now().Add(timeout)

	var capturedCookies []*network.Cookie
	loggedIn := false

	for time.Now().Before(deadline) {
		time.Sleep(pollInterval)

		var currentURL string
		var cookies []*network.Cookie

		err := chromedp.Run(ctx,
			chromedp.Location(&currentURL),
			chromedp.ActionFunc(func(ctx context.Context) error {
				var e error
				cookies, e = storage.GetCookies().Do(ctx)
				return e
			}),
		)
		if err != nil {
			// Window was closed — treat as cancellation.
			break
		}

		// Must have left the sign-in page.
		leftSignIn := !strings.Contains(currentURL, "sign_in") &&
			!strings.Contains(currentURL, "sign_up")

		// Must have at least one auth cookie.
		hasAuthCookie := false
		for _, c := range cookies {
			if authCookieNames[c.Name] {
				hasAuthCookie = true
				break
			}
		}

		if leftSignIn && hasAuthCookie {
			loggedIn = true
			capturedCookies = cookies
			break
		}
	}

	if !loggedIn {
		return map[string]interface{}{
			"success": false,
			"error":   "Login timeout or browser closed. Please try again.",
		}
	}

	// Collect rendered enrollment links while the authenticated browser is open.
	courses := thinkificBrowseLibrary(ctx, baseURL)

	var refreshedCookies []*network.Cookie
	if err := chromedp.Run(ctx, chromedp.ActionFunc(func(ctx context.Context) error {
		var err error
		refreshedCookies, err = storage.GetCookies().Do(ctx)
		return err
	})); err == nil {
		capturedCookies = refreshedCookies
	}

	site, _ := url.Parse(baseURL)
	var parts []string
	if site != nil {
		host := strings.ToLower(site.Hostname())
		for _, cookie := range capturedCookies {
			domain := strings.ToLower(strings.TrimPrefix(cookie.Domain, "."))
			if cookie.Value != "" && domain != "" &&
				(host == domain || (strings.HasPrefix(cookie.Domain, ".") && strings.HasSuffix(host, "."+domain))) {
				parts = append(parts, cookie.Name+"="+cookie.Value)
			}
		}
	}
	if len(parts) == 0 {
		return map[string]interface{}{
			"success": false,
			"error":   "No cookies captured. Please try again.",
		}
	}

	a.thinkific = ThinkificState{
		cookies: strings.Join(parts, "; "), baseURL: baseURL, libraryCourses: courses,
	}

	return map[string]interface{}{"success": true}
}

// thinkificNormaliseURL ensures a scheme is present and strips any path,
// returning only the base URL (scheme + host), e.g. "https://mysite.thinkific.com".
func thinkificNormaliseURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "https://") {
		raw = "https://" + raw
	}
	// Strip everything from the first path segment onward.
	raw = thinkificBaseURLRe.ReplaceAllString(raw, "$1")
	raw = strings.TrimRight(raw, "/")
	return raw
}

// thinkificExtractSignInURL decides which URL to open in Chrome for login.
// If the user supplied a custom path (e.g. mysite.com/my/login), that full URL
// is used directly. If only a bare domain was given, the default
// "<baseURL>/users/sign_in" is returned.
func thinkificExtractSignInURL(rawURL, baseURL string) string {
	// Ensure the raw URL has a scheme so we can parse it cleanly.
	withScheme := rawURL
	if !strings.HasPrefix(withScheme, "http://") && !strings.HasPrefix(withScheme, "https://") {
		withScheme = "https://" + withScheme
	}

	// Extract everything after the host (the path portion).
	pathPart := thinkificPathRe.ReplaceAllString(withScheme, "$1")
	pathPart = strings.TrimRight(pathPart, "/")

	// If the user gave us a real path, honour it.
	if pathPart != "" && pathPart != "/" {
		return baseURL + pathPart
	}

	// Default Thinkific login page.
	return baseURL + "/users/sign_in"
}

// ── HTTP Headers ───────────────────────────────────────────────────────────

func thinkificHeaders(cookies string) map[string]string {
	return map[string]string{
		"User-Agent": "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36",
		"Accept":     "application/json",
		"Cookie":     cookies,
	}
}

// ── Course Listing ─────────────────────────────────────────────────────────

// Only links into the course player are enrollment evidence in Learner Hub.
const thinkificEnrollmentLinks = `
(() => {
	const coursePath = /^\/courses\/take\/([a-z0-9_-]+)(?:\/|$)/i;
	const libraryPath = /^\/hub\/library(?:\/bundles\/[^/]+)?\/?$/;
	if (!libraryPath.test(location.pathname) &&
		!/^\/(?:hub|enrollments|enrollments\/[^/]+|dashboard|users\/student_dashboard)\/?$/.test(location.pathname)) {
		return {ready: true, courses: [], pages: []};
	}
	const root = document.querySelector('main') || document;
	const courses = [];
	const pages = [];
	for (const link of root.querySelectorAll('a[href]')) {
		const url = new URL(link.href, location.href);
		if (url.origin !== location.origin) continue;
		const match = coursePath.exec(url.pathname);
		if (match) {
			const card = libraryPath.test(location.pathname) ?
				link.closest('section[aria-labelledby], article, [role="region"]') : null;
			const heading = card?.querySelector('h2,h3,h4') || link.querySelector('h2,h3,h4');
			const image = card?.querySelector('img') || link.querySelector('img');
			courses.push({Slug: match[1], Name: heading?.textContent.trim() || '',
				ImageURL: image?.currentSrc || image?.src || ''});
		} else if (libraryPath.test(url.pathname) &&
			(/\/bundles\//.test(url.pathname) || url.searchParams.has('page') ||
				link.rel === 'next' || /^(next|load more)$/i.test(link.textContent.trim()))) {
			pages.push(url.pathname + url.search);
		}
	}
	return {ready: courses.length > 0 || pages.length > 0, courses, pages};
})()
`

func thinkificBrowseLibrary(ctx context.Context, baseURL string) []ThinkificCourse {
	pages := []string{"/hub/library", "/hub/library?filter=bundle", "/hub"}
	var courses []ThinkificCourse
	seenPages := make(map[string]bool)
	seenCourses := make(map[string]int)
	for i := 0; i < len(pages); i++ {
		path := pages[i]
		if seenPages[path] {
			continue
		}
		seenPages[path] = true
		if i == 2 && len(courses) == 0 {
			pages = append(pages, "/enrollments", "/dashboard")
		}
		pageCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		err := chromedp.Run(pageCtx, chromedp.Navigate(baseURL+path))
		for err == nil {
			var page struct {
				Ready   bool
				Courses []ThinkificCourse
				Pages   []string
			}
			err = chromedp.Run(pageCtx, chromedp.Evaluate(thinkificEnrollmentLinks, &page))
			if page.Ready {
				for _, course := range page.Courses {
					key := strings.ToLower(course.Slug)
					if position, ok := seenCourses[key]; ok {
						if courses[position].Name == "" {
							courses[position].Name = course.Name
						}
						if courses[position].ImageURL == "" {
							courses[position].ImageURL = course.ImageURL
						}
						continue
					}
					seenCourses[key] = len(courses)
					courses = append(courses, course)
				}
				pages = append(pages, page.Pages...)
				break
			}
			select {
			case <-pageCtx.Done():
				err = pageCtx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
		cancel()
	}
	return courses
}

// thinkificExtractImage tries every known image field from a Thinkific API object.
// Different site versions / plans expose different field names.
func thinkificExtractImage(obj map[string]interface{}) string {
	for _, field := range []string{
		"logo",
		"course_card_image_url",
		"card_image_url",
		"banner_image_url",
		"image_url",
		"thumbnail_url",
		"cover_image_url",
		"image",
	} {
		if v := jsonStr(obj, field); v != "" {
			return v
		}
	}
	return ""
}

// thinkificScrapeOGImage fetches the HTML of a URL and returns the og:image content,
// or "" if none is found.
func thinkificScrapeOGImage(pageURL string, hdrs map[string]string) string {
	pageData, s, e := httpGetJSON(pageURL, hdrs)
	if e != nil || s != 200 {
		return ""
	}
	// Try both attribute orderings of <meta property="og:image" content="...">
	for _, re := range []*regexp.Regexp{
		thinkificOGImageRe1,
		thinkificOGImageRe2,
		thinkificOGImageRe3,
	} {
		if m := re.FindSubmatch(pageData); len(m) > 1 && string(m[1]) != "" {
			return string(m[1])
		}
	}
	return ""
}

func (a *App) thinkificGetCourses() []map[string]interface{} {
	hdrs := thinkificHeaders(a.thinkific.cookies)
	hdrs["Referer"] = a.thinkific.baseURL + "/"

	courses := append([]ThinkificCourse(nil), a.thinkific.libraryCourses...)
	for i := range courses {
		course := &courses[i]
		if course.Name == "" {
			course.Name = course.Slug
			if data, status, err := httpGetJSON(a.thinkific.baseURL+"/api/course_player/v2/courses/"+course.Slug, hdrs); err == nil && status == 200 {
				var response map[string]interface{}
				if json.Unmarshal(data, &response) == nil {
					detail := jsonMap(response, "course")
					if detail == nil {
						detail = response
					}
					if name := jsonStr(detail, "name"); name != "" {
						course.Name = name
					}
					if course.ImageURL == "" {
						course.ImageURL = thinkificExtractImage(detail)
					}
				}
			}
		}
		course.FolderName = sanitizeFilename(course.Name)
	}

	if len(courses) == 0 {
		for _, endpoint := range []string{"/api/course_player/v2/enrollments", "/api/v0/enrollments"} {
			data, status, err := httpGetJSON(a.thinkific.baseURL+endpoint, hdrs)
			if err == nil && status == 200 {
				courses = a.thinkificParseEnrollments(data, hdrs)
				if len(courses) > 0 {
					break
				}
			}
		}
	}

	a.thinkific.courses = courses

	result := make([]map[string]interface{}, len(courses))
	for i, c := range courses {
		dir := filepath.Join(a.platformDir(), c.FolderName)
		dlStatus := thinkificBackupStatus(dir)
		result[i] = map[string]interface{}{
			"name":        c.Name,
			"preview_url": c.ImageURL,
			"downloaded":  dlStatus != "none",
			"dl_status":   dlStatus,
		}
	}
	return result
}

func (a *App) thinkificParseEnrollments(data []byte, hdrs map[string]string) []ThinkificCourse {
	var raw interface{}
	if json.Unmarshal(data, &raw) != nil {
		return nil
	}

	var items []interface{}
	switch v := raw.(type) {
	case []interface{}:
		items = v
	case map[string]interface{}:
		for _, key := range []string{"items", "enrollments", "courses"} {
			if arr, ok := v[key].([]interface{}); ok {
				items = arr
				break
			}
		}
	}

	var courses []ThinkificCourse
	seen := map[string]bool{}

	for _, item := range items {
		im, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		slug := jsonStr(im, "slug")
		if slug == "" {
			slug = jsonStr(im, "course_slug")
		}
		if slug == "" || seen[slug] {
			continue
		}
		seen[slug] = true

		name := jsonStr(im, "name")
		if name == "" {
			name = jsonStr(im, "course_name")
		}
		if name == "" {
			name = slug
		}
		imageURL := thinkificExtractImage(im)

		// Enrich from course detail API if name is still just the slug or imageURL is empty
		if name == slug || imageURL == "" {
			if detail, s, e := httpGetJSON(a.thinkific.baseURL+"/api/course_player/v2/courses/"+slug, hdrs); e == nil && s == 200 {
				var dm map[string]interface{}
				if json.Unmarshal(detail, &dm) == nil {
					if co, ok := dm["course"].(map[string]interface{}); ok {
						if n := jsonStr(co, "name"); n != "" {
							name = n
						}
						if imageURL == "" {
							imageURL = thinkificExtractImage(co)
						}
					} else {
						if n := jsonStr(dm, "name"); name == slug && n != "" {
							name = n
						}
						if imageURL == "" {
							imageURL = thinkificExtractImage(dm)
						}
					}
				}
			}
		}

		// Final fallback: scrape og:image from the course HTML page
		if imageURL == "" {
			imageURL = thinkificScrapeOGImage(a.thinkific.baseURL+"/courses/"+slug, hdrs)
		}

		courses = append(courses, ThinkificCourse{
			Slug:       slug,
			Name:       name,
			ImageURL:   imageURL,
			FolderName: sanitizeFilename(name),
		})
	}
	return courses
}

const thinkificCompleteVersion = "thinkific-v3"

func thinkificBackupStatus(dir string) string {
	status := courseDownloadStatus(dir)
	if status == "complete" {
		marker, _ := os.ReadFile(filepath.Join(dir, ".complete"))
		if string(marker) != thinkificCompleteVersion {
			return "partial"
		}
	}
	return status
}

func (a *App) thinkificDownloadBatch(indices []int) {
	a.emit("batch_started", map[string]interface{}{"count": len(indices)})
	for qi, idx := range indices {
		if a.cancel.Load() {
			break
		}
		a.emit("batch_progress", map[string]interface{}{
			"queue_pos": qi, "queue_total": len(indices),
		})
		if !a.thinkificDownloadOne(idx) {
			if a.cancel.Load() {
				break
			}
		}
	}
	a.emit("batch_done", map[string]interface{}{})
}

func (a *App) thinkificDownloadOne(index int) bool {
	if index < 0 || index >= len(a.thinkific.courses) {
		a.emit("dl_error", map[string]interface{}{"index": index, "message": "Invalid course index."})
		return false
	}
	for attempt := 1; attempt <= 3; attempt++ {
		ok, retry := a.thinkificDownloadOneAttempt(index)
		if ok {
			return true
		}
		if !retry || a.cancel.Load() {
			return false
		}
		if attempt < 3 {
			a.emit("dl_progress", map[string]interface{}{
				"index": index, "current": 0, "total": 0,
				"filename": fmt.Sprintf("Error, retrying... (%d/3)", attempt),
				"percent":  0,
			})
			time.Sleep(time.Duration(3*attempt) * time.Second)
		}
	}
	return false
}

func (a *App) thinkificDownloadOneAttempt(index int) (ok bool, retryable bool) {
	defer func() {
		if r := recover(); r != nil {
			a.emit("dl_error", map[string]interface{}{
				"index": index, "message": fmt.Sprintf("Error: %v", r),
			})
			ok = false
			retryable = true
		}
	}()

	course := a.thinkific.courses[index]
	hdrs := thinkificHeaders(a.thinkific.cookies)
	hdrs["Referer"] = a.thinkific.baseURL + "/"

	courseDir := filepath.Join(a.platformDir(), course.FolderName)
	if err := os.MkdirAll(courseDir, 0755); err != nil {
		a.emit("dl_error", map[string]interface{}{"index": index, "message": "Could not create course folder."})
		return false, false
	}
	marker := filepath.Join(courseDir, ".complete")
	if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
		a.emit("dl_error", map[string]interface{}{"index": index, "message": "Could not reset course completion status."})
		return false, false
	}
	a.emit("dl_started", map[string]interface{}{"index": index, "folder": courseDir})

	// Clean leftover .part files
	filepath.Walk(courseDir, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && filepath.Ext(path) == ".part" {
			os.Remove(path)
		}
		return nil
	})

	// Fetch course data
	data, status, err := httpGetJSON(a.thinkific.baseURL+"/api/course_player/v2/courses/"+course.Slug, hdrs)
	if err != nil || status != 200 {
		a.emit("dl_error", map[string]interface{}{
			"index": index, "message": fmt.Sprintf("Failed to fetch course (HTTP %d)", status),
		})
		return false, true
	}

	var courseData map[string]interface{}
	if json.Unmarshal(data, &courseData) != nil {
		a.emit("dl_error", map[string]interface{}{"index": index, "message": "Failed to parse course data"})
		return false, true
	}

	courseObj := jsonMap(courseData, "course")
	contents := jsonArray(courseData, "contents")
	chapters := jsonArray(courseData, "chapters")
	if len(contents) == 0 {
		a.emit("dl_error", map[string]interface{}{"index": index, "message": "Thinkific returned no lessons."})
		return false, true
	}

	// Build chapter-id → name map
	chMap := map[float64]string{}
	for _, ch := range chapters {
		if cm, ok2 := ch.(map[string]interface{}); ok2 {
			if id, ok3 := cm["id"].(float64); ok3 {
				chMap[id] = jsonStr(cm, "name")
			}
		}
	}

	// Download cover image
	coverURL := ""
	if courseObj != nil {
		coverURL = jsonStr(courseObj, "logo")
	}
	if coverURL == "" {
		if pageData, s, e := httpGetJSON(a.thinkific.baseURL+"/courses/"+course.Slug, hdrs); e == nil && s == 200 {
			if m := thinkificCoverOGRe.FindSubmatch(pageData); len(m) > 1 {
				coverURL = string(m[1])
			}
		}
	}
	if coverURL != "" {
		ext := "jpg"
		if parts := strings.Split(strings.Split(coverURL, "?")[0], "."); len(parts) > 1 {
			if e := parts[len(parts)-1]; len(e) <= 4 {
				ext = e
			}
		}
		coverPath := filepath.Join(courseDir, "cover."+ext)
		if _, err2 := os.Stat(coverPath); os.IsNotExist(err2) {
			downloadToFileSimple(coverURL, coverPath, hdrs)
		}
	}

	// Preserve the existing numbered chapter folders for partial backups.
	chSeq := map[float64]int{}
	seqIdx := 1
	for _, ch := range chapters {
		if cm2, ok2 := ch.(map[string]interface{}); ok2 {
			if id, ok3 := cm2["id"].(float64); ok3 {
				chSeq[id] = seqIdx
				seqIdx++
			}
		}
	}
	chPad := len(fmt.Sprintf("%d", len(chapters)))
	if chPad < 2 {
		chPad = 2
	}

	total := len(contents) + 1
	current := 1
	pad := len(fmt.Sprintf("%d", len(contents)))
	if pad < 2 {
		pad = 2
	}

	var failedLessons []string
	for i, rawContent := range contents {
		if a.cancel.Load() {
			a.emit("dl_cancelled", map[string]interface{}{"index": index})
			return false, false
		}

		cm, ok2 := rawContent.(map[string]interface{})
		if !ok2 {
			failedLessons = append(failedLessons, fmt.Sprintf("Lesson %d", i+1))
			continue
		}

		current++

		lessonName := jsonStr(cm, "name")
		if lessonName == "" {
			lessonName = fmt.Sprintf("Lesson_%d", i+1)
		}

		chID, _ := cm["chapter_id"].(float64)
		chName := chMap[chID]
		if chName == "" {
			chName = "Extras"
		}

		contentableID, _ := cm["contentable_id"].(float64)
		lessonID := int(contentableID)
		ctype := jsonStr(cm, "contentable_type")

		safeName := fmt.Sprintf("%0*d. %s", pad, i+1, sanitizeFilename(lessonName))
		// Number the chapter folder too: "01. Welcome!"
		chIdx := chSeq[chID]
		if chIdx == 0 {
			chIdx = len(chSeq) + 1 // put unknowns at the end
		}
		var chFolderName string
		if chName == "Extras" {
			chFolderName = "Extras"
		} else {
			chFolderName = fmt.Sprintf("%0*d. %s", chPad, chIdx, sanitizeFilename(chName))
		}
		chDir := filepath.Join(courseDir, chFolderName)
		if err := os.MkdirAll(chDir, 0755); err != nil {
			failedLessons = append(failedLessons, lessonName+" (cannot create folder)")
			continue
		}

		a.emit("dl_progress", map[string]interface{}{
			"index": index, "current": current, "total": total,
			"filename": lessonName, "percent": 0,
		})

		if lessonID == 0 {
			failedLessons = append(failedLessons, lessonName+" (missing lesson ID)")
			continue
		}

		var lessonErr error
		switch ctype {
		case "Pdf":
			lessonErr = a.thinkificDownloadPDF(lessonID, filepath.Join(chDir, safeName+".pdf"), hdrs)
		case "Download":
			lessonErr = a.thinkificDownloadFiles(lessonID, safeName, chDir, hdrs)
		case "HtmlItem":
			lessonErr = a.thinkificSaveHTMLItem(lessonID, safeName, chDir, hdrs)
		default:
			lessonErr = a.thinkificDownloadLesson(lessonID, safeName, chDir, hdrs, index, current, total, lessonName)
		}
		if lessonErr != nil {
			failedLessons = append(failedLessons, lessonName+" ("+lessonErr.Error()+")")
		} else {
			a.emit("dl_progress", map[string]interface{}{
				"index": index, "current": current, "total": total,
				"filename": lessonName, "percent": 100,
			})
		}
		time.Sleep(300 * time.Millisecond)
	}

	if a.cancel.Load() {
		a.emit("dl_cancelled", map[string]interface{}{"index": index})
		return false, false
	}
	if len(failedLessons) > 0 {
		a.emit("dl_error", map[string]interface{}{
			"index":   index,
			"message": fmt.Sprintf("%d lessons incomplete. %s", len(failedLessons), strings.Join(failedLessons, "; ")),
		})
		return false, false
	}
	if err := os.WriteFile(marker, []byte(thinkificCompleteVersion), 0644); err != nil {
		a.emit("dl_error", map[string]interface{}{"index": index, "message": "Could not save course completion status."})
		return false, false
	}
	a.emit("dl_complete", map[string]interface{}{"index": index, "folder": courseDir})
	return true, false
}

// ── Lesson Downloaders ─────────────────────────────────────────────────────

func (a *App) thinkificLessonData(resource string, id int, hdrs map[string]string) (map[string]interface{}, error) {
	endpoint := fmt.Sprintf("%s/api/course_player/v2/%s/%d", a.thinkific.baseURL, resource, id)
	data, status, err := httpGetJSON(endpoint, hdrs)
	if err != nil || status != 200 {
		return nil, fmt.Errorf("could not fetch %s (HTTP %d)", resource, status)
	}
	var response map[string]interface{}
	if err := json.Unmarshal(data, &response); err != nil || response == nil {
		return nil, fmt.Errorf("invalid %s response", resource)
	}
	return response, nil
}

func (a *App) thinkificDownloadPDF(id int, dest string, hdrs map[string]string) error {
	if thinkificIsPDF(dest) {
		return nil
	}
	response, err := a.thinkificLessonData("pdfs", id, hdrs)
	if err != nil {
		return err
	}
	pdf := jsonMap(response, "pdf")
	if pdf == nil {
		pdf = response
	}
	if downloadable, ok := pdf["downloadable"].(bool); ok && !downloadable {
		return fmt.Errorf("download disabled by Thinkific")
	}
	rawURL := jsonStr(pdf, "url")
	if rawURL == "" {
		return fmt.Errorf("missing PDF download URL")
	}
	return a.thinkificSavePDF(rawURL, dest, hdrs)
}

func (a *App) thinkificSavePDF(rawURL, dest string, hdrs map[string]string) error {
	temp := dest + ".part"
	defer os.Remove(temp)
	if err := a.thinkificSaveAsset(rawURL, temp, hdrs); err != nil {
		return fmt.Errorf("PDF download failed")
	}
	if !thinkificIsPDF(temp) {
		return fmt.Errorf("download did not contain a PDF")
	}
	return os.Rename(temp, dest)
}

func thinkificIsPDF(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var header [5]byte
	if _, err := io.ReadFull(f, header[:]); err != nil || string(header[:]) != "%PDF-" {
		return false
	}
	end, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return false
	}
	tail := make([]byte, min(end, 1024))
	if _, err := f.ReadAt(tail, end-int64(len(tail))); err != nil {
		return false
	}
	return bytes.HasSuffix(bytes.TrimSpace(tail), []byte("%%EOF"))
}

func thinkificIsMP4(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}

	// Inspect top-level box boundaries without reading the video payload.
	var fileType, metadata, media bool
	for offset := int64(0); offset < info.Size(); {
		var header [8]byte
		if _, err := f.ReadAt(header[:], offset); err != nil {
			return false
		}
		size := uint64(binary.BigEndian.Uint32(header[:4]))
		headerSize := uint64(len(header))
		if size == 1 {
			var extended [8]byte
			if _, err := f.ReadAt(extended[:], offset+int64(headerSize)); err != nil {
				return false
			}
			size = binary.BigEndian.Uint64(extended[:])
			headerSize += uint64(len(extended))
		}
		if size < headerSize || size > uint64(info.Size()-offset) {
			return false
		}
		if size > headerSize {
			switch string(header[4:]) {
			case "ftyp":
				fileType = true
			case "moov":
				metadata = true
			case "mdat":
				media = true
			}
		}
		offset += int64(size)
	}
	return fileType && metadata && media
}

func (a *App) thinkificSaveAsset(rawURL, dest string, hdrs map[string]string) error {
	base, err := url.Parse(a.thinkific.baseURL)
	if err != nil {
		return err
	}
	asset, err := base.Parse(rawURL)
	if err != nil || asset.Host == "" || (asset.Scheme != "https" && asset.Scheme != "http") {
		return fmt.Errorf("invalid attachment URL")
	}
	headers := map[string]string{"User-Agent": hdrs["User-Agent"], "Referer": hdrs["Referer"], "Accept": "*/*"}
	if asset.Scheme == base.Scheme && strings.EqualFold(asset.Host, base.Host) {
		headers["Cookie"] = hdrs["Cookie"]
	}
	return a.downloadToFile(asset.String(), dest, headers, nil)
}

func (a *App) thinkificDownloadLesson(
	lessonID int, safeName, chDir string,
	hdrs map[string]string,
	index, current, total int,
	lessonName string,
) error {
	response, err := a.thinkificLessonData("lessons", lessonID, hdrs)
	if err != nil {
		return err
	}

	lesson := jsonMap(response, "lesson")
	if lesson == nil {
		lesson = response
	}
	if err := a.thinkificSaveHTML(jsonStr(lesson, "html_text"),
		filepath.Join(chDir, safeName+".html"), lessonName); err != nil {
		return err
	}

	videoURL := jsonStr(lesson, "video_url")
	if videoURL == "" {
		videoURL = jsonStr(lesson, "video_embed_url")
	}
	if videoURL != "" {
		if err := a.thinkificDownloadVideo(videoURL,
			filepath.Join(chDir, safeName+".mp4"),
			index, current, total, lessonName); err != nil {
			return fmt.Errorf("video download failed")
		}
	}
	files := jsonArray(response, "download_files")
	if len(files) == 0 {
		files = jsonArray(lesson, "download_files")
	}
	return a.thinkificSaveAttachments(files, safeName, chDir, hdrs)
}

func (a *App) thinkificDownloadFiles(lessonID int, safeName, chDir string, hdrs map[string]string) error {
	for _, resource := range []string{"downloads", "lessons"} {
		response, err := a.thinkificLessonData(resource, lessonID, hdrs)
		if err != nil {
			continue
		}
		files := jsonArray(response, "download_files")
		for _, key := range []string{"download", "lesson"} {
			if len(files) == 0 {
				files = jsonArray(jsonMap(response, key), "download_files")
			}
		}
		if len(files) > 0 {
			return a.thinkificSaveAttachments(files, safeName, chDir, hdrs)
		}
	}
	return fmt.Errorf("Thinkific returned no attachment links")
}

func (a *App) thinkificSaveAttachments(files []interface{}, safeName, chDir string, hdrs map[string]string) error {
	var failed int
	for i, item := range files {
		file, _ := item.(map[string]interface{})
		rawURL := jsonStr(file, "download_url")
		if rawURL == "" {
			failed++
			continue
		}
		name := jsonStr(file, "file_name")
		if name == "" {
			name = jsonStr(file, "label")
		}
		if name == "" {
			name = "attachment"
		}
		dest := filepath.Join(chDir, fmt.Sprintf("%s - %02d - %s", safeName, i+1, sanitizeFilename(name)))
		isPDF := strings.EqualFold(filepath.Ext(dest), ".pdf")
		if info, err := os.Stat(dest); err == nil && info.Mode().IsRegular() &&
			info.Size() > 0 && (!isPDF || thinkificIsPDF(dest)) {
			continue
		}
		var err error
		if isPDF {
			err = a.thinkificSavePDF(rawURL, dest, hdrs)
		} else {
			err = a.thinkificSaveAsset(rawURL, dest, hdrs)
		}
		if err != nil {
			failed++
		}
	}
	if failed != 0 {
		return fmt.Errorf("%d attachment downloads failed", failed)
	}
	return nil
}

func (a *App) thinkificSaveHTMLItem(lessonID int, safeName, chDir string, hdrs map[string]string) error {
	response, err := a.thinkificLessonData("html_items", lessonID, hdrs)
	if err != nil {
		return err
	}
	item := jsonMap(response, "html_item")
	if item == nil {
		item = response
	}
	for _, key := range []string{"html_text", "body", "content"} {
		if content := jsonStr(item, key); strings.TrimSpace(content) != "" {
			return a.thinkificSaveHTML(content, filepath.Join(chDir, safeName+".html"), safeName)
		}
	}
	return fmt.Errorf("Thinkific returned an empty text lesson")
}

var wistiaIDRe = regexp.MustCompile(
	`(?i)(?:wistia_async_|fast\.wistia\.com/embed/(?:medias|iframe)/|hashedId["']?\s*[:=]\s*["'])([a-z0-9]+)`)

var thinkificCDNRe = regexp.MustCompile(
	`(https://(?:d2p6ecj15pyavq|d1fto35gcfffzn)\.cloudfront\.net/[^\s"']+\.(?:mp4|m3u8)|` +
		`https://player-api\.thinkific\.com/(?:hls|api/video)/[^\s"']+)`)

func (a *App) thinkificDownloadVideo(
	videoURL, outputPath string,
	index, current, total int,
	lessonName string,
) error {
	if thinkificIsMP4(outputPath) {
		a.emit("dl_progress", map[string]interface{}{
			"index": index, "current": current, "total": total,
			"filename": lessonName + " (already downloaded)", "percent": 100,
		})
		return nil
	}

	// Fetch the lesson player page to detect the video provider
	pageHdrs := map[string]string{
		"User-Agent": "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36",
		"Accept":     "text/html,*/*",
		"Cookie":     a.thinkific.cookies,
		"Referer":    a.thinkific.baseURL + "/",
	}

	pageData, _, pageErr := httpGetJSON(videoURL, pageHdrs)
	pageText := string(pageData)
	downloadURL := ""

	if pageErr == nil && pageText != "" {
		if m := wistiaIDRe.FindStringSubmatch(pageText); len(m) > 1 {
			downloadURL = "https://fast.wistia.com/embed/iframe/" + m[1]
		}
		if downloadURL == "" {
			if m := thinkificCDNRe.FindStringSubmatch(pageText); len(m) > 1 {
				downloadURL = m[1]
			}
		}
		if downloadURL == "" {
			if m := thinkificPlayerEmbRe.FindStringSubmatch(pageText); len(m) > 1 {
				downloadURL = "https://player.thinkific.com/embed/" + m[1]
			}
		}
		if downloadURL == "" {
			if m := thinkificMp4Re.FindString(pageText); m != "" {
				downloadURL = m
			}
		}
	}
	if downloadURL == "" {
		downloadURL = videoURL
	}

	a.emit("dl_progress", map[string]interface{}{
		"index": index, "current": current, "total": total,
		"filename": lessonName, "percent": 0,
	})

	progress := func(dl, tb int64) {
		pct := 50.0
		if tb > 0 {
			pct = float64(dl) / float64(tb) * 100.0
		}
		a.emit("dl_progress", map[string]interface{}{
			"index": index, "current": current, "total": total,
			"filename": lessonName, "percent": pct,
		})
	}

	workDir, err := os.MkdirTemp(filepath.Dir(outputPath), ".video-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(workDir)
	temp := filepath.Join(workDir, "video.mp4")
	err = a.runYtdlp(filepath.Join(workDir, "video.%(ext)s"), downloadURL, progress,
		"--add-headers=Cookie:"+a.thinkific.cookies,
		"--concurrent-fragments", "8",
		"--abort-on-unavailable-fragments",
		"--remux-video", "mp4",
	)
	if err != nil {
		if a.cancel.Load() || strings.Contains(err.Error(), "cancelled") {
			return err
		}
		a.emit("dl_progress", map[string]interface{}{
			"index": index, "current": current, "total": total,
			"filename": lessonName + " (video failed)", "percent": 0,
		})
		return err
	}
	if !thinkificIsMP4(temp) {
		return fmt.Errorf("download did not contain a complete MP4")
	}
	if err := os.Rename(temp, outputPath); err != nil {
		return err
	}

	a.emit("dl_progress", map[string]interface{}{
		"index": index, "current": current, "total": total,
		"filename": lessonName, "percent": 100,
	})
	return nil
}

// ── HTML Saver ─────────────────────────────────────────────────────────────

func (a *App) thinkificSaveHTML(content, filePath, title string) error {
	content = strings.TrimSpace(content)
	if content == "" {
		return nil
	}
	if existing, err := os.ReadFile(filePath); err == nil &&
		bytes.HasSuffix(bytes.TrimSpace(existing), []byte("</body></html>")) {
		return nil
	}

	doc := fmt.Sprintf(`<!DOCTYPE html>
<html><head>
<meta charset="UTF-8"><meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>%s</title>
<style>
body { font-family: system-ui, sans-serif; max-width: 800px; margin: 40px auto; padding: 0 20px; line-height: 1.6; color: #333; }
h1 { color: #0d242f; border-bottom: 2px solid #0d242f; padding-bottom: 10px; }
img { max-width: 100%%; } a { color: #0066cc; }
</style>
</head><body>
<h1>%s</h1>
%s
</body></html>`,
		html.EscapeString(title),
		html.EscapeString(title),
		content,
	)

	temp := filePath + ".part"
	defer os.Remove(temp)
	if err := os.WriteFile(temp, []byte(doc), 0644); err != nil {
		return err
	}
	return os.Rename(temp, filePath)
}
