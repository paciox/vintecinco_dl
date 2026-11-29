package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	cdpruntime "github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
)

// Skool API constants.
const (
	skoolAPIBase = "https://api2.skool.com"
	skoolWebBase = "https://www.skool.com"
)

// SkoolGroup represents a Skool community group (producer).
type SkoolGroup struct {
	Slug       string
	Name       string
	CoverURL   string
	NumCourses int
	FolderName string
}

// SkoolCourse represents a single course within a Skool group (internal use).
type SkoolCourse struct {
	ID         string
	ShortName  string
	Title      string
	NumModules int
}

// SkoolState keeps the browser session and a snapshot of the user's communities.
type SkoolState struct {
	browser *skoolBrowser
	groups  []SkoolGroup
}

type skoolBrowser struct {
	ctx   context.Context
	close func()
}

// stripEmoji removes emoji and non-renderable symbols from a string.
func stripEmoji(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r > 0xFFFF {
			continue
		}
		if unicode.Is(unicode.So, r) || unicode.Is(unicode.Sk, r) {
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// skoolLogin opens the official login page. Chrome handles account credentials,
// verification, and session cookies in its own temporary browser profile.
func (a *App) skoolLogin() map[string]interface{} {
	fail := func(message string) map[string]interface{} {
		return map[string]interface{}{"success": false, "error": message}
	}
	if !a.skoolLoginMu.TryLock() {
		return fail("Skool sign-in is already open in Chrome.")
	}
	defer a.skoolLoginMu.Unlock()

	opts := []chromedp.ExecAllocatorOption{
		chromedp.Flag("headless", false),
		chromedp.NoFirstRun,
		chromedp.NoDefaultBrowserCheck,
		chromedp.WindowSize(1100, 800),
	}
	root := a.ctx
	if root == nil {
		root = context.Background()
	}
	allocator, cancelAlloc := chromedp.NewExecAllocator(root, opts...)
	ctx, cancelTab := chromedp.NewContext(allocator)
	session := &skoolBrowser{ctx: ctx, close: func() {
		cancelTab()
		cancelAlloc()
	}}
	keep := false
	defer func() {
		if !keep {
			session.close()
		}
	}()

	if err := chromedp.Run(ctx, chromedp.Navigate(skoolWebBase+"/login")); err != nil {
		return fail("Could not open Chrome for Skool. Check that Chrome is installed.")
	}

	// Only identify whether a user is signed in. Do not read account details.
	signedIn := `(() => {
		if (location.origin !== "https://www.skool.com" || location.pathname === "/login") return false;
		const entry = document.getElementById("__NEXT_DATA__");
		return !!(entry && JSON.parse(entry.textContent).props?.pageProps?.self?.id);
	})()`
	wait, cancelWait := context.WithTimeout(ctx, 5*time.Minute)
	defer cancelWait()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		var ready bool
		err := chromedp.Run(wait, chromedp.Evaluate(signedIn, &ready))
		if err == nil && ready {
			break
		}
		select {
		case <-wait.Done():
			return fail("Skool sign-in was not completed. Reopen it and finish signing in on Skool in Chrome.")
		case <-ticker.C:
		}
	}

	groups, err := session.get(skoolAPIBase+"/self/groups?limit=50&prefs=false", false)
	if err != nil {
		return fail("Unable to load Skool communities. " + err.Error())
	}
	items, ok := groups["groups"].([]interface{})
	if !ok {
		return fail("Skool returned an unexpected response for communities.")
	}
	a.closeSkoolBrowser()
	a.skool = SkoolState{browser: session, groups: skoolParseGroups(items)}
	keep = true
	return map[string]interface{}{"success": true}
}

func (a *App) closeSkoolBrowser() {
	if a.skool.browser != nil {
		a.skool.browser.close()
	}
}

func skoolParseGroups(groups []interface{}) []SkoolGroup {
	var result []SkoolGroup
	for _, group := range groups {
		data, ok := group.(map[string]interface{})
		if !ok {
			continue
		}
		slug := jsonStr(data, "name")
		if slug == "" {
			continue
		}
		meta := jsonMap(data, "metadata")
		name := stripEmoji(jsonStr(meta, "display_name"))
		if name == "" {
			name = slug
		}
		numCourses, _ := meta["num_courses"].(float64)
		result = append(result, SkoolGroup{
			Slug: slug, Name: name, CoverURL: jsonStr(meta, "cover_small_url"),
			NumCourses: int(numCourses), FolderName: sanitizeFilename(name),
		})
	}
	return result
}

func (b *skoolBrowser) get(address string, classroom bool) (map[string]interface{}, error) {
	if b == nil || b.ctx.Err() != nil {
		return nil, fmt.Errorf("open Skool again to sign in")
	}
	var response struct {
		Status int
		Data   map[string]interface{}
	}
	ctx, cancel := context.WithTimeout(b.ctx, 28*time.Second)
	defer cancel()
	// Pass only the classroom data used by the downloader back to Go.
	script := fmt.Sprintf(`(async () => {
		if (location.origin !== %q) return {status: 401};
		const response = await fetch(%q, {credentials: "include", signal: AbortSignal.timeout(22000)});
		if (new URL(response.url).pathname === "/login") return {status: 401};
		if (!response.ok) return {status: response.status};
		if (!%t) return {status: response.status, data: await response.json()};
		const doc = new DOMParser().parseFromString(await response.text(), "text/html");
		const script = doc.getElementById("__NEXT_DATA__");
		if (!script) return {status: response.status};
		const props = JSON.parse(script.textContent).props?.pageProps;
		if (!props?.self?.id) return {status: 401};
		return {status: response.status, data: {allCourses: props.allCourses, course: props.course}};
	})()`, skoolWebBase, address, classroom)
	err := chromedp.Run(ctx, chromedp.Evaluate(script, &response, func(p *cdpruntime.EvaluateParams) *cdpruntime.EvaluateParams {
		return p.WithAwaitPromise(true)
	}))
	if err != nil {
		return nil, fmt.Errorf("could not read Skool in Chrome; keep its window open")
	}
	switch response.Status {
	case 401:
		return nil, fmt.Errorf("Skool sign-in is required")
	case 403:
		return nil, fmt.Errorf("Skool refused access (HTTP 403) in the browser")
	case 200:
		if response.Data != nil {
			return response.Data, nil
		}
		return nil, fmt.Errorf("Skool returned an unexpected page")
	default:
		return nil, fmt.Errorf("Skool returned HTTP %d", response.Status)
	}
}

func skoolClassroomURL(slug, course, module string) string {
	address := skoolWebBase + "/" + url.PathEscape(slug) + "/classroom"
	if course != "" {
		address += "/" + url.PathEscape(course)
	}
	if module != "" {
		address += "?md=" + url.QueryEscape(module)
	}
	return address
}

// skoolGetCourses returns groups as downloadable items for the frontend.
func (a *App) skoolGetCourses() []map[string]interface{} {
	result := make([]map[string]interface{}, len(a.skool.groups))
	for i, g := range a.skool.groups {
		dlStatus := courseDownloadStatus(filepath.Join(a.platformDir(), g.FolderName))
		result[i] = map[string]interface{}{
			"name":        g.Name,
			"preview_url": g.CoverURL,
			"lessons":     g.NumCourses,
			"downloaded":  dlStatus != "none",
			"dl_status":   dlStatus,
		}
	}
	return result
}

// skoolFetchGroupCourses fetches all accessible courses within a group.
func (a *App) skoolFetchGroupCourses(slug string) ([]SkoolCourse, error) {
	pageProps, err := a.skool.browser.get(skoolClassroomURL(slug, "", ""), true)
	if err != nil {
		return nil, err
	}
	allCourses := jsonArray(pageProps, "allCourses")

	var courses []SkoolCourse

	for _, c := range allCourses {
		cm, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		meta := jsonMap(cm, "metadata")
		if meta == nil {
			continue
		}
		if !skoolHasCourseAccess(meta["hasAccess"]) {
			continue
		}
		if priv, ok := meta["privacy"].(float64); ok && priv == 2 {
			continue
		}

		title := jsonStr(meta, "title")
		if title == "" {
			title = jsonStr(cm, "name")
		}
		numMods := 0
		if nm, ok := meta["numModules"].(float64); ok {
			numMods = int(nm)
		}

		courses = append(courses, SkoolCourse{
			ID:         jsonStr(cm, "id"),
			ShortName:  jsonStr(cm, "name"),
			Title:      title,
			NumModules: numMods,
		})
	}
	return courses, nil
}

// Skool represents access as 0 or 1 and some responses use a boolean.
func skoolHasCourseAccess(value interface{}) bool {
	return value == true || value == float64(1)
}

// skoolGetModules fetches all modules (lessons) for a course.
func (a *App) skoolGetModules(slug, courseShortName string) ([]map[string]interface{}, error) {
	pageProps, err := a.skool.browser.get(skoolClassroomURL(slug, courseShortName, ""), true)
	if err != nil {
		return nil, err
	}
	courseData := jsonMap(pageProps, "course")
	if courseData == nil {
		return nil, fmt.Errorf("Skool did not return this course's lessons")
	}

	children := jsonArray(courseData, "children")
	var modules []map[string]interface{}

	// The course name is used as the default section for standalone modules
	courseMeta := jsonMap(jsonMap(courseData, "course"), "metadata")
	courseTitle := "Course"
	if courseMeta != nil {
		if ct := jsonStr(courseMeta, "title"); ct != "" {
			courseTitle = ct
		}
	}

	for _, section := range children {
		sm, ok := section.(map[string]interface{})
		if !ok {
			continue
		}
		sectionCourse := jsonMap(sm, "course")
		if sectionCourse == nil {
			continue
		}

		unitType := jsonStr(sectionCourse, "unitType")
		sectionMeta := jsonMap(sectionCourse, "metadata")

		if unitType == "module" {
			// Standalone module (direct child of course, not inside a set)
			if sectionMeta == nil {
				continue
			}
			modules = append(modules, map[string]interface{}{
				"section":   courseTitle,
				"title":     jsonStr(sectionMeta, "title"),
				"videoLink": jsonStr(sectionMeta, "videoLink"),
				"desc":      jsonStr(sectionMeta, "desc"),
				"resources": jsonStr(sectionMeta, "resources"),
				"moduleId":  jsonStr(sectionCourse, "id"),
			})
			continue
		}

		// unitType == "set": section with sub-lessons
		sectionTitle := "Section"
		if sectionMeta != nil {
			if t := jsonStr(sectionMeta, "title"); t != "" {
				sectionTitle = t
			}
		}

		sectionChildren := jsonArray(sm, "children")
		for _, mod := range sectionChildren {
			mm, ok := mod.(map[string]interface{})
			if !ok {
				continue
			}
			modCourse := jsonMap(mm, "course")
			if modCourse == nil {
				continue
			}
			if jsonStr(modCourse, "unitType") != "module" {
				continue
			}
			modMeta := jsonMap(modCourse, "metadata")
			if modMeta == nil {
				continue
			}

			modules = append(modules, map[string]interface{}{
				"section":   sectionTitle,
				"title":     jsonStr(modMeta, "title"),
				"videoLink": jsonStr(modMeta, "videoLink"),
				"desc":      jsonStr(modMeta, "desc"),
				"resources": jsonStr(modMeta, "resources"),
				"moduleId":  jsonStr(modCourse, "id"),
			})
		}
	}

	return modules, nil
}

// skoolFetchModuleDesc fetches the description for a single module by requesting
// its page individually (the listing only includes desc for the selected module).
func (a *App) skoolFetchModuleDesc(slug, courseShortName, moduleID string) string {
	pageProps, err := a.skool.browser.get(skoolClassroomURL(slug, courseShortName, moduleID), true)
	if err != nil {
		return ""
	}
	courseData := jsonMap(pageProps, "course")
	if courseData == nil {
		return ""
	}

	// Find the module in children (it should now have desc populated)
	var findDesc func(children []interface{}) string
	findDesc = func(children []interface{}) string {
		for _, child := range children {
			cm, _ := child.(map[string]interface{})
			if cm == nil {
				continue
			}
			cc := jsonMap(cm, "course")
			if cc != nil && jsonStr(cc, "id") == moduleID {
				meta := jsonMap(cc, "metadata")
				if meta != nil {
					return jsonStr(meta, "desc")
				}
			}
			// Check nested children (inside sets)
			if sub := jsonArray(cm, "children"); len(sub) > 0 {
				if d := findDesc(sub); d != "" {
					return d
				}
			}
		}
		return ""
	}

	return findDesc(jsonArray(courseData, "children"))
}

// skoolDownloadOne downloads all courses from a single Skool group.
func (a *App) skoolDownloadOne(index int) bool {
	if index < 0 || index >= len(a.skool.groups) {
		a.emit("dl_error", map[string]interface{}{"index": index, "message": "Invalid group."})
		return false
	}

	group := a.skool.groups[index]
	groupDir := filepath.Join(a.platformDir(), group.FolderName)
	os.MkdirAll(groupDir, 0755)

	a.emit("dl_started", map[string]interface{}{"index": index, "folder": groupDir})

	// Fetch courses for this group
	courses, err := a.skoolFetchGroupCourses(group.Slug)
	if err != nil {
		a.emit("dl_error", map[string]interface{}{"index": index, "message": err.Error()})
		return false
	}
	if len(courses) == 0 {
		a.emit("dl_error", map[string]interface{}{"index": index, "message": "No courses found in group."})
		return false
	}

	// Fetch all modules and count total lessons for progress
	type courseModules struct {
		title     string
		shortName string
		courseNum int
		modules   []map[string]interface{}
	}

	var allCourses []courseModules
	totalLessons := 0

	for ci, course := range courses {
		if a.cancel.Load() {
			a.emit("dl_cancelled", map[string]interface{}{"index": index})
			return false
		}
		a.emit("dl_progress", map[string]interface{}{
			"index": index, "current": 0, "total": 0,
			"filename": fmt.Sprintf("Loading course %d/%d: %s", ci+1, len(courses), course.Title),
			"percent":  0,
		})
		modules, err := a.skoolGetModules(group.Slug, course.ShortName)
		if err != nil {
			a.emit("dl_error", map[string]interface{}{"index": index, "message": err.Error()})
			return false
		}
		allCourses = append(allCourses, courseModules{
			title:     course.Title,
			shortName: course.ShortName,
			courseNum: ci + 1,
			modules:   modules,
		})
		totalLessons += len(modules)
	}

	currentLesson := 0

	for _, cm := range allCourses {
		if a.cancel.Load() {
			a.emit("dl_cancelled", map[string]interface{}{"index": index})
			return false
		}

		courseDir := filepath.Join(groupDir, sanitizeFilename(fmt.Sprintf("%02d - %s", cm.courseNum, cm.title)))
		currentSection := ""
		sectionNum := 0
		lessonNum := 0

		for _, mod := range cm.modules {
			if a.cancel.Load() {
				a.emit("dl_cancelled", map[string]interface{}{"index": index})
				return false
			}

			section := mod["section"].(string)
			title := mod["title"].(string)
			videoLink, _ := mod["videoLink"].(string)
			desc, _ := mod["desc"].(string)
			resourcesStr, _ := mod["resources"].(string)

			if section != currentSection {
				currentSection = section
				sectionNum++
				lessonNum = 0
			}
			lessonNum++
			currentLesson++

			sectionDir := filepath.Join(courseDir, sanitizeFilename(fmt.Sprintf("%02d - %s", sectionNum, section)))
			lessonDir := filepath.Join(sectionDir, sanitizeFilename(fmt.Sprintf("%02d - %s", lessonNum, title)))
			os.MkdirAll(lessonDir, 0755)

			a.emit("dl_progress", map[string]interface{}{
				"index": index, "current": currentLesson, "total": totalLessons,
				"filename": title, "percent": 0,
			})

			// Fetch description if not in listing data
			if desc == "" || desc == "false" {
				if mid, _ := mod["moduleId"].(string); mid != "" {
					desc = a.skoolFetchModuleDesc(group.Slug, cm.shortName, mid)
				}
			}

			// Save description as HTML
			if desc != "" && desc != "[v2][{\"type\":\"paragraph\"}]" {
				descPath := filepath.Join(lessonDir, "description.html")
				if _, err := os.Stat(descPath); os.IsNotExist(err) {
					html := skoolDescToHTML(desc)
					os.WriteFile(descPath, []byte(html), 0644)
				}
			}

			// Download video
			if videoLink != "" {
				if !videoExists(lessonDir) && !skoolVideoExists(lessonDir, title) {
					cleanURL := videoLink
					if strings.Contains(videoLink, "?") {
						cleanURL = strings.Split(videoLink, "?")[0]
					}
					if strings.Contains(videoLink, "vimeo.com") {
						cleanURL = strings.Split(videoLink, "?")[0]
					}

					outputTemplate := filepath.Join(lessonDir, sanitizeFilename(title)+".%(ext)s")
					progress := func(dl, tb int64) {
						pct := 50.0
						if tb > 0 {
							pct = float64(dl) / float64(tb) * 100.0
						}
						a.emit("dl_progress", map[string]interface{}{
							"index": index, "current": currentLesson, "total": totalLessons,
							"filename": title, "percent": pct,
						})
					}

					extraArgs := []string{}
					if strings.Contains(videoLink, "vimeo.com") {
						extraArgs = append(extraArgs, "--referer", skoolWebBase+"/")
					}
					if err := a.runYtdlp(outputTemplate, cleanURL, progress, extraArgs...); err != nil {
						cleanYtdlpTempFiles(outputTemplate)
					}
				}
			}

			// Download resources
			if resourcesStr != "" {
				var resources []map[string]interface{}
				if json.Unmarshal([]byte(resourcesStr), &resources) == nil {
					for _, res := range resources {
						resTitle, _ := res["title"].(string)
						resLink, _ := res["link"].(string)
						if resLink == "" || resTitle == "" {
							continue
						}

						if strings.HasPrefix(resLink, "http") {
							ext := filepath.Ext(strings.Split(resLink, "?")[0])
							downloadExts := map[string]bool{
								".pdf": true, ".zip": true, ".doc": true, ".docx": true,
								".xls": true, ".xlsx": true, ".ppt": true, ".pptx": true,
								".png": true, ".jpg": true, ".mp3": true,
							}
							if downloadExts[strings.ToLower(ext)] {
								filePath := filepath.Join(lessonDir, sanitizeFilename(resTitle)+ext)
								if _, err := os.Stat(filePath); os.IsNotExist(err) {
									downloadToFileSimple(resLink, filePath, map[string]string{
										"User-Agent": "Mozilla/5.0",
									})
								}
								continue
							}
						}

						resPath := filepath.Join(lessonDir, sanitizeFilename(resTitle)+".txt")
						if _, err := os.Stat(resPath); os.IsNotExist(err) {
							os.WriteFile(resPath, []byte(resTitle+"\n"+resLink+"\n"), 0644)
						}
					}
				}
			}
		}
	}

	markCourseComplete(groupDir)
	a.emit("dl_complete", map[string]interface{}{"index": index, "folder": groupDir})
	return true
}

// skoolDescToHTML converts a Skool [v2] rich-text description to simple HTML.
// The format is a TipTap/ProseMirror JSON array prefixed with "[v2]".
func skoolDescToHTML(desc string) string {
	if !strings.HasPrefix(desc, "[v2]") {
		// Plain text — wrap in paragraphs
		return "<p>" + strings.ReplaceAll(desc, "\n", "</p><p>") + "</p>"
	}
	raw := desc[4:]
	var nodes []interface{}
	if json.Unmarshal([]byte(raw), &nodes) != nil {
		return desc
	}
	var b strings.Builder
	b.WriteString("<!DOCTYPE html><html><head><meta charset=\"utf-8\"></head><body>\n")
	for _, n := range nodes {
		nm, _ := n.(map[string]interface{})
		if nm == nil {
			continue
		}
		skoolRenderNode(&b, nm)
	}
	b.WriteString("</body></html>")
	return b.String()
}

func skoolRenderNode(b *strings.Builder, node map[string]interface{}) {
	ntype := jsonStr(node, "type")
	content := jsonArray(node, "content")

	switch ntype {
	case "paragraph":
		b.WriteString("<p>")
		for _, c := range content {
			if cm, ok := c.(map[string]interface{}); ok {
				skoolRenderNode(b, cm)
			}
		}
		b.WriteString("</p>\n")
	case "heading":
		level := "2"
		if l, ok := node["attrs"].(map[string]interface{}); ok {
			if lv, ok := l["level"].(float64); ok {
				level = fmt.Sprintf("%d", int(lv))
			}
		}
		b.WriteString("<h" + level + ">")
		for _, c := range content {
			if cm, ok := c.(map[string]interface{}); ok {
				skoolRenderNode(b, cm)
			}
		}
		b.WriteString("</h" + level + ">\n")
	case "text":
		text := jsonStr(node, "text")
		marks := jsonArray(node, "marks")
		for _, m := range marks {
			if mm, ok := m.(map[string]interface{}); ok {
				switch jsonStr(mm, "type") {
				case "bold":
					text = "<b>" + text + "</b>"
				case "italic":
					text = "<i>" + text + "</i>"
				case "link":
					attrs, _ := mm["attrs"].(map[string]interface{})
					href := jsonStr(attrs, "href")
					if href != "" {
						text = "<a href=\"" + href + "\">" + text + "</a>"
					}
				}
			}
		}
		b.WriteString(text)
	case "unorderedList", "bulletList":
		b.WriteString("<ul>\n")
		for _, c := range content {
			if cm, ok := c.(map[string]interface{}); ok {
				skoolRenderNode(b, cm)
			}
		}
		b.WriteString("</ul>\n")
	case "orderedList":
		b.WriteString("<ol>\n")
		for _, c := range content {
			if cm, ok := c.(map[string]interface{}); ok {
				skoolRenderNode(b, cm)
			}
		}
		b.WriteString("</ol>\n")
	case "listItem":
		b.WriteString("<li>")
		for _, c := range content {
			if cm, ok := c.(map[string]interface{}); ok {
				skoolRenderNode(b, cm)
			}
		}
		b.WriteString("</li>\n")
	case "image":
		attrs, _ := node["attrs"].(map[string]interface{})
		src := jsonStr(attrs, "src")
		if src != "" {
			b.WriteString("<img src=\"" + src + "\">\n")
		}
	case "blockquote":
		b.WriteString("<blockquote>")
		for _, c := range content {
			if cm, ok := c.(map[string]interface{}); ok {
				skoolRenderNode(b, cm)
			}
		}
		b.WriteString("</blockquote>\n")
	default:
		for _, c := range content {
			if cm, ok := c.(map[string]interface{}); ok {
				skoolRenderNode(b, cm)
			}
		}
	}
}

// skoolVideoExists checks if a video file with the given title already exists.
func skoolVideoExists(dir, title string) bool {
	sanitized := sanitizeFilename(title)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() {
			name := e.Name()
			ext := filepath.Ext(name)
			base := strings.TrimSuffix(name, ext)
			if base == sanitized && (ext == ".mp4" || ext == ".mkv" || ext == ".webm") {
				return true
			}
		}
	}
	return false
}

// skoolDownloadBatch downloads multiple Skool groups sequentially.
func (a *App) skoolDownloadBatch(indices []int) {
	a.emit("batch_started", map[string]interface{}{"count": len(indices)})
	for qi, idx := range indices {
		if a.cancel.Load() {
			break
		}
		a.emit("batch_progress", map[string]interface{}{
			"queue_pos": qi, "queue_total": len(indices),
		})
		if !a.skoolDownloadOne(idx) {
			break
		}
	}
	a.emit("batch_done", map[string]interface{}{})
}
