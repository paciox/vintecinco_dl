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
	return b.request("GET", address, classroom)
}

func (b *skoolBrowser) request(method, address string, classroom bool) (map[string]interface{}, error) {
	if b == nil || b.ctx.Err() != nil {
		return nil, fmt.Errorf("open Skool again to sign in")
	}
	var response struct {
		Status int
		Data   map[string]interface{}
		Body   string
	}
	ctx, cancel := context.WithTimeout(b.ctx, 28*time.Second)
	defer cancel()
	// Pass only the classroom data used by the downloader back to Go.
	script := fmt.Sprintf(`(async () => {
		if (location.origin !== %q) return {status: 401};
		const response = await fetch(%q, {method: %q, credentials: "include", signal: AbortSignal.timeout(22000)});
		if (new URL(response.url).pathname === "/login") return {status: 401};
		if (!response.ok) return {status: response.status};
		if (!%t) return {status: response.status, body: await response.text()};
		const doc = new DOMParser().parseFromString(await response.text(), "text/html");
		const script = doc.getElementById("__NEXT_DATA__");
		if (!script) return {status: response.status};
		const props = JSON.parse(script.textContent).props?.pageProps;
		if (!props?.self?.id) return {status: 401};
		return {status: response.status, data: {allCourses: props.allCourses, course: props.course, selectedModule: props.selectedModule, pinnedPosts: props.pinnedPosts, video: props.video, postTree: props.postTree}};
	})()`, skoolWebBase, address, method, classroom)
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
	case 200, 201:
		if response.Body != "" {
			if err := json.Unmarshal([]byte(response.Body), &response.Data); err != nil {
				return nil, fmt.Errorf("Skool returned an unexpected response")
			}
			var cursor struct{ Last json.RawMessage }
			if json.Unmarshal([]byte(response.Body), &cursor) == nil && len(cursor.Last) > 0 && response.Data != nil {
				response.Data["last"] = strings.Trim(string(cursor.Last), "\"")
			}
		}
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
		dlStatus := skoolBackupStatus(filepath.Join(a.platformDir(), g.FolderName))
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
				"section": courseTitle,
				"title":   jsonStr(sectionMeta, "title"),

				"moduleId": jsonStr(sectionCourse, "id"),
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
				"section": sectionTitle,
				"title":   jsonStr(modMeta, "title"),

				"moduleId": jsonStr(modCourse, "id"),
			})
		}
	}

	return modules, nil
}

// skoolDownloadOne downloads all courses from a single Skool group.
func (a *App) skoolDownloadOne(index int) bool {
	if index < 0 || index >= len(a.skool.groups) {
		a.emit("dl_error", map[string]interface{}{"index": index, "message": "Invalid group."})
		return false
	}

	group := a.skool.groups[index]
	groupDir := filepath.Join(a.platformDir(), group.FolderName)
	if err := os.MkdirAll(groupDir, 0755); err != nil {
		a.emit("dl_error", map[string]interface{}{"index": index, "message": "Could not create the Skool backup folder."})
		return false
	}

	a.emit("dl_started", map[string]interface{}{"index": index, "folder": groupDir})

	marker := filepath.Join(groupDir, ".complete")
	if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
		a.emit("dl_error", map[string]interface{}{"index": index, "message": "Could not reset Skool backup status."})
		return false
	}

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

	type lesson struct {
		course, module, title, dir string
	}
	var lessons []lesson
	links := make(map[string]string)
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
		courseDir := filepath.Join(groupDir, sanitizeFilename(fmt.Sprintf("%02d - %s", ci+1, course.Title)))
		currentSection := ""
		sectionNum := 0
		lessonNum := 0
		for _, mod := range modules {
			section := jsonStr(mod, "section")
			title := jsonStr(mod, "title")
			if section != currentSection {
				currentSection = section
				sectionNum++
				lessonNum = 0
			}
			lessonNum++
			sectionDir := filepath.Join(courseDir, sanitizeFilename(fmt.Sprintf("%02d - %s", sectionNum, section)))
			dir := filepath.Join(sectionDir, skoolLessonFolderName(fmt.Sprintf("%02d - %s", lessonNum, title)))
			module := jsonStr(mod, "moduleId")
			lessons = append(lessons, lesson{course.ShortName, module, title, dir})
			if module != "" {
				links[module] = filepath.Join(dir, "description.html")
			}
		}
	}
	totalLessons := len(lessons)
	var failed []string
	groupFiles := make(skoolFiles)
	reusedFiles, downloadedFiles := 0, 0
	for i, lesson := range lessons {
		if a.cancel.Load() {
			a.emit("dl_cancelled", map[string]interface{}{"index": index})
			return false
		}
		phase := "checking"
		progress := func(dl, total int64) {
			percent := 0.0
			if total > 0 {
				percent = float64(dl) * 100 / float64(total)
			}
			a.emit("dl_progress", map[string]interface{}{
				"index": index, "current": i + 1, "total": totalLessons,
				"filename": lesson.title, "percent": percent, "phase": phase,
				"reused": reusedFiles, "saved": downloadedFiles,
			})
		}
		onActivity := func(activity string) {
			phase = activity
			switch activity {
			case "reused":
				reusedFiles++
			case "saved":
				downloadedFiles++
			}
			progress(0, 0)
		}
		progress(0, 0)
		files, err := a.skoolExportLesson(group.Slug, lesson.course, lesson.module, lesson.title, lesson.dir, links, progress, onActivity)
		if err != nil {
			rel, relErr := filepath.Rel(groupDir, lesson.dir)
			if relErr != nil {
				rel = lesson.title
			}
			failed = append(failed, rel+": "+err.Error())
			continue
		}
		for file, size := range files {
			path, err := filepath.Rel(groupDir, filepath.Join(lesson.dir, file))
			if err != nil || !filepath.IsLocal(path) {
				failed = append(failed, lesson.title+" (could not verify the file path)")
				continue
			}
			groupFiles[path] = size
		}
	}

	if len(failed) > 0 {
		report := fmt.Sprintf("%d incomplete lesson(s)\n\n%s\n", len(failed), strings.Join(failed, "\n"))
		message := fmt.Sprintf("%d lessons incomplete. %s", len(failed), failed[0])
		if err := skoolWrite(filepath.Join(groupDir, skoolFailureReport), []byte(report)); err == nil {
			message = fmt.Sprintf("%d lessons incomplete. Use Open folder to see %s. %s", len(failed), skoolFailureReport, failed[0])
		}
		if !a.cancel.Load() {
			a.emit("dl_error", map[string]interface{}{"index": index, "message": message})
			return false
		}
	}
	if a.cancel.Load() {
		a.emit("dl_cancelled", map[string]interface{}{"index": index})
		return false
	}
	if totalLessons == 0 {
		a.emit("dl_error", map[string]interface{}{"index": index, "message": "Skool returned no lessons."})
		return false
	}
	if err := skoolWriteFiles(groupDir, groupFiles); err != nil {
		a.emit("dl_error", map[string]interface{}{"index": index, "message": "Could not save the Skool backup file list."})
		return false
	}
	if err := skoolWrite(marker, []byte(skoolCompleteVersion)); err != nil {
		a.emit("dl_error", map[string]interface{}{"index": index, "message": "Could not save Skool backup status."})
		return false
	}
	_ = os.Remove(filepath.Join(groupDir, skoolFailureReport))
	a.emit("dl_complete", map[string]interface{}{
		"index": index, "folder": groupDir, "reused": reusedFiles, "saved": downloadedFiles,
	})
	return true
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
