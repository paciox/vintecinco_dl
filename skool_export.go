package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"html"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const skoolCompleteVersion = "skool-v2"
const skoolManifestName = ".skool-files.json"

var skoolPlainLink = regexp.MustCompile("https?://[^\\s<>]+")

type skoolFiles map[string]int64

func skoolReadFiles(dir string) skoolFiles {
	files := make(skoolFiles)
	if data, err := os.ReadFile(filepath.Join(dir, skoolManifestName)); err == nil {
		if json.Unmarshal(data, &files) != nil || files == nil {
			files = make(skoolFiles)
		}
	}
	return files
}

func skoolBackupStatus(dir string) string {
	status := courseDownloadStatus(dir)
	if status != "complete" {
		return status
	}
	marker, err := os.ReadFile(filepath.Join(dir, ".complete"))
	if err != nil || string(marker) != skoolCompleteVersion {
		return "partial"
	}
	files := skoolReadFiles(dir)
	if len(files) == 0 {
		return "partial"
	}
	for name, size := range files {
		if !filepath.IsLocal(name) || !skoolValidAsset(filepath.Join(dir, name), strings.ToLower(filepath.Ext(name)), size) {
			return "partial"
		}
	}
	return "complete"
}

func skoolHasFile(path string, size int64) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0 && (size == 0 || size == info.Size())
}

func skoolWrite(path string, data []byte) error {
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) {
		return nil
	}
	temp := path + ".part"
	defer os.Remove(temp)
	if err := os.WriteFile(temp, data, 0644); err != nil {
		return err
	}
	return os.Rename(temp, path)
}

func skoolWriteFiles(dir string, files skoolFiles) error {
	data, err := json.MarshalIndent(files, "", "  ")
	if err != nil {
		return err
	}
	return skoolWrite(filepath.Join(dir, skoolManifestName), data)
}

type skoolLessonExport struct {
	app      *App
	dir      string
	previous skoolFiles
	files    skoolFiles
	failed   []string
}

func (e *skoolLessonExport) record(name string) {
	info, err := os.Stat(filepath.Join(e.dir, name))
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		e.failed = append(e.failed, "could not verify "+filepath.Base(name))
		return
	}
	e.files[name] = info.Size()
}

func (e *skoolLessonExport) checkpoint() {
	for name, size := range e.files {
		e.previous[name] = size
	}
	if err := skoolWriteFiles(e.dir, e.previous); err != nil {
		e.failed = append(e.failed, "could not save the resume checkpoint")
	}
}

func (a *App) skoolExportLesson(group, course, module, title, dir string, links map[string]string, progress ProgressFn) (skoolFiles, error) {
	if module == "" {
		return nil, fmt.Errorf("missing lesson ID")
	}
	source := skoolClassroomURL(group, course, module)
	props, err := a.skool.browser.get(source, true)
	if err != nil {
		return nil, err
	}
	metadata := skoolModuleMetadata(jsonArray(jsonMap(props, "course"), "children"), module)
	if metadata == nil || jsonStr(props, "selectedModule") != module {
		return nil, fmt.Errorf("Skool did not return the requested lesson")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("could not create the lesson folder")
	}
	export := skoolLessonExport{app: a, dir: dir, previous: skoolReadFiles(dir), files: make(skoolFiles)}

	var page strings.Builder
	page.WriteString("<!doctype html><html><head><meta charset=\"utf-8\"><meta name=\"viewport\" content=\"width=device-width\"><title>")
	page.WriteString(html.EscapeString(title))
	page.WriteString("</title><style>body{font:16px/1.6 system-ui;max-width:850px;margin:2rem auto;padding:0 1rem}img,video{max-width:100%;height:auto}article{border-top:1px solid #ccc;margin-top:1em;padding-top:1em}article article{margin-left:1.25em}p{white-space:pre-wrap}</style></head><body><h1>")
	page.WriteString(html.EscapeString(title))
	page.WriteString("</h1><p>" + skoolLink(source, "Open lesson on Skool") + "</p>")
	page.WriteString(export.renderDescription(jsonStr(metadata, "desc")))

	video := jsonStr(metadata, "videoLink")
	if video == "" {
		video = skoolPlaybackURL(jsonMap(props, "video"))
	}
	if video != "" {
		if path := export.saveVideo(video, title, progress); path != "" {
			page.WriteString("<p>" + skoolLink(path, "Open local video") + "</p>")
		}
	} else if jsonStr(metadata, "videoId") != "" {
		export.failed = append(export.failed, "Skool did not return the lesson video")
	}
	pinnedPosts := make(map[string]map[string]interface{})
	var postSlugs []string
	queuePost := func(post map[string]interface{}) {
		if slug := jsonStr(post, "name"); slug != "" && pinnedPosts[slug] == nil {
			pinnedPosts[slug] = post
			postSlugs = append(postSlugs, slug)
		}
	}
	for _, pinned := range jsonArray(props, "pinnedPosts") {
		card, _ := pinned.(map[string]interface{})
		queuePost(jsonMap(card, "post"))
	}
	if resources := skoolObjects(metadata["resources"]); len(resources) > 0 {
		page.WriteString("<h2>Resources</h2><ul>")
		for _, resource := range resources {
			dest := jsonStr(resource, "link")
			name := jsonStr(resource, "title")
			if name == "" {
				name = "Resource"
			}
			ext := skoolResourceExtension(dest)
			contentType := ""
			if ext == "" && !a.cancel.Load() {
				contentType, ext = skoolDirectResource(dest)
			}
			if ext != "" {
				legacy := sanitizeFilename(name) + ext
				dest = export.saveAsset(dest, name, contentType, legacy, false)
			}
			link := skoolLink(dest, name)
			if target := skoolWebURL(dest); target != nil &&
				(target.Hostname() == "www.skool.com" || target.Hostname() == "skool.com") {
				segments := strings.Split(strings.Trim(target.Path, "/"), "/")
				if len(segments) == 2 && segments[0] == group && skoolMayBePost(segments[1]) {
					if linked, err := a.skool.browser.get(target.String(), true); err == nil {
						queuePost(jsonMap(jsonMap(linked, "postTree"), "post"))
					}
				}
				if len(segments) == 3 && segments[0] == group && segments[1] == "classroom" {
					if local := links[target.Query().Get("md")]; local != "" {
						if rel, err := filepath.Rel(dir, local); err == nil {
							link = skoolAnchor(skoolLocalURL(rel), html.EscapeString(name))
						}
					}
				}
			}
			page.WriteString("<li>" + link + "</li>")
		}
		page.WriteString("</ul>")
	}

	for _, slug := range postSlugs {
		export.renderDiscussion(&page, group, pinnedPosts[slug])
	}
	page.WriteString("</body></html>")
	if err := skoolWrite(filepath.Join(dir, "description.html"), []byte(page.String())); err != nil {
		export.failed = append(export.failed, "could not save the lesson page")
	} else {
		export.record("description.html")
	}
	export.checkpoint()
	if len(export.failed) > 0 {
		return export.files, fmt.Errorf("%s", strings.Join(export.failed, ", "))
	}
	return export.files, nil
}

func skoolMayBePost(segment string) bool {
	switch segment {
	case "", "about", "calendar", "classroom", "members", "map", "leaderboards", "plans", "settings":
		return false
	}
	return true
}

func skoolModuleMetadata(nodes []interface{}, module string) map[string]interface{} {
	for _, item := range nodes {
		node, _ := item.(map[string]interface{})
		course := jsonMap(node, "course")
		if jsonStr(course, "id") == module {
			return jsonMap(course, "metadata")
		}
		if meta := skoolModuleMetadata(jsonArray(node, "children"), module); meta != nil {
			return meta
		}
	}
	return nil
}

func skoolObjects(value interface{}) []map[string]interface{} {
	var objects []map[string]interface{}
	switch value := value.(type) {
	case string:
		_ = json.Unmarshal([]byte(value), &objects)
	case []interface{}:
		for _, item := range value {
			if object, ok := item.(map[string]interface{}); ok {
				objects = append(objects, object)
			}
		}
	}
	return objects
}

func skoolField(data map[string]interface{}, keys ...string) string {
	for _, key := range keys {
		if value := jsonStr(data, key); value != "" {
			return value
		}
	}
	return ""
}

func skoolWebURL(address string) *url.URL {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Host == "" || parsed.User != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return nil
	}
	return parsed
}

func skoolLink(address, label string) string {
	text := html.EscapeString(label)
	if skoolWebURL(address) != nil {
		return skoolAnchor(address, text)
	}
	if filepath.IsLocal(address) {
		return skoolAnchor(skoolLocalURL(address), text)
	}
	return text
}

func skoolLocalURL(name string) string {
	return (&url.URL{Path: filepath.ToSlash(name)}).EscapedPath()
}

func skoolAnchor(address, escapedLabel string) string {
	return "<a href=\"" + html.EscapeString(address) + "\">" + escapedLabel + "</a>"
}

func skoolResourceExtension(address string) string {
	target := skoolWebURL(address)
	if target == nil {
		return ""
	}
	ext := strings.ToLower(filepath.Ext(target.Path))
	switch ext {
	case ".pdf", ".doc", ".docx", ".odt", ".xls", ".xlsx", ".csv", ".ppt", ".pptx",
		".zip", ".epub", ".txt", ".rtf", ".png", ".jpg", ".jpeg", ".gif", ".webp",
		".svg", ".avif", ".mp3", ".m4a", ".wav", ".mp4", ".webm", ".mov":
		return ext
	}
	return ""
}

// A resource can point straight to a file without an extension. Follow normal
// HTTP redirects and inspect the advertised type; retain ordinary webpage links.
func skoolDirectResource(address string) (string, string) {
	target := skoolWebURL(address)
	if target == nil || target.Scheme != "https" {
		return "", ""
	}
	switch target.Hostname() {
	case "skool.com", "www.skool.com", "api2.skool.com":
		return "", ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, address, nil)
	if err != nil {
		return "", ""
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", ""
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", ""
	}
	contentType, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	_, disposition, _ := mime.ParseMediaType(res.Header.Get("Content-Disposition"))
	if ext := skoolResourceExtension("https://example.invalid/" + url.PathEscape(disposition["filename"])); ext != "" {
		return contentType, ext
	}
	switch contentType {
	case "application/pdf":
		return contentType, ".pdf"
	case "application/zip":
		return contentType, ".zip"
	case "application/msword":
		return contentType, ".doc"
	case "application/vnd.openxmlformats-officedocument.wordprocessingml.document":
		return contentType, ".docx"
	case "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":
		return contentType, ".xlsx"
	case "application/vnd.openxmlformats-officedocument.presentationml.presentation":
		return contentType, ".pptx"
	case "audio/mpeg":
		return contentType, ".mp3"
	}
	for _, ext := range []string{".png", ".jpg", ".gif", ".webp"} {
		if strings.HasPrefix(contentType, "image/") && mime.TypeByExtension(ext) == contentType {
			return contentType, ext
		}
	}
	return "", ""
}

func skoolValidAsset(path, ext string, size int64) bool {
	if !skoolHasFile(path, size) {
		return false
	}
	switch ext {
	case ".pdf":
		return thinkificIsPDF(path)
	case ".zip", ".docx", ".xlsx", ".pptx", ".epub", ".odt":
		r, err := zip.OpenReader(path)
		if err != nil {
			return false
		}
		r.Close()
		return true
	case ".mp4":
		return thinkificIsMP4(path)
	case ".gif", ".jpg", ".jpeg", ".png":
		f, err := os.Open(path)
		if err != nil {
			return false
		}
		defer f.Close()
		_, _, err = image.DecodeConfig(f)
		return err == nil
	}
	return true
}

func (e *skoolLessonExport) saveAsset(address, name, contentType, legacy string, inline bool) string {
	target := skoolWebURL(address)
	if target == nil {
		e.failed = append(e.failed, "invalid attachment URL")
		return ""
	}
	ext := skoolResourceExtension(address)
	if ext == "" {
		contentType, _, _ = mime.ParseMediaType(contentType)
		if legacy != "" {
			ext = strings.ToLower(filepath.Ext(legacy))
		} else if extensions, _ := mime.ExtensionsByType(contentType); len(extensions) > 0 {
			ext = extensions[0]
		} else if inline {
			ext = ".img"
		} else {
			ext = ".bin"
		}
	}
	if legacy != "" && skoolValidAsset(filepath.Join(e.dir, legacy), ext, e.previous[legacy]) {
		e.record(legacy)
		return filepath.ToSlash(legacy)
	}
	query := target.Query()
	for key := range query {
		lower := strings.ToLower(key)
		if strings.HasPrefix(lower, "x-amz-") || lower == "token" || lower == "expires" ||
			lower == "signature" || lower == "key-pair-id" || lower == "policy" {
			query.Del(key)
		}
	}
	id := sha256.Sum256([]byte(target.Scheme + "://" + target.Host + target.Path + "?" + query.Encode()))
	file := filepath.Join("assets", fmt.Sprintf("%x%s", id[:10], ext))
	path := filepath.Join(e.dir, file)
	if !skoolValidAsset(path, ext, e.previous[file]) {
		temp := path + ".pending"
		defer os.Remove(temp)
		err := e.app.downloadToFile(address, temp, map[string]string{"Referer": skoolWebBase + "/"}, nil)
		if err != nil || !skoolValidAsset(temp, ext, 0) || os.Rename(temp, path) != nil {
			e.failed = append(e.failed, "could not save attachment "+name)
			return address
		}
	}
	e.record(file)
	e.checkpoint()
	return filepath.ToSlash(file)
}

func skoolPlaybackURL(video map[string]interface{}) string {
	id := jsonStr(video, "playbackId")
	token := jsonStr(video, "playbackToken")
	if id == "" || token == "" || jsonStr(video, "drmToken") != "" {
		return ""
	}
	return "https://stream.mux.com/" + url.PathEscape(id) + ".m3u8?token=" + url.QueryEscape(token)
}

func (e *skoolLessonExport) saveVideo(address, title string, progress ProgressFn) string {
	if skoolWebURL(address) == nil {
		e.failed = append(e.failed, "invalid video URL")
		return ""
	}
	stem := sanitizeFilename(title)
	for _, ext := range []string{".mp4", ".mkv", ".webm", ".mov"} {
		for _, name := range []string{stem + ext, "video" + ext} {
			if skoolValidAsset(filepath.Join(e.dir, name), ext, e.previous[name]) {
				e.record(name)
				return name
			}
		}
	}
	work, err := os.MkdirTemp(e.dir, ".skool-video-")
	if err != nil {
		e.failed = append(e.failed, "could not create the video work folder")
		return ""
	}
	defer os.RemoveAll(work)
	err = e.app.runYtdlp(filepath.Join(work, "video.%(ext)s"), address, progress, "--referer", skoolWebBase+"/", "--abort-on-unavailable-fragments")
	if err == nil {
		for _, ext := range []string{".mp4", ".mkv", ".webm", ".mov"} {
			temp := filepath.Join(work, "video"+ext)
			name := stem + ext
			if skoolValidAsset(temp, ext, 0) && os.Rename(temp, filepath.Join(e.dir, name)) == nil {
				e.record(name)
				e.checkpoint()
				return name
			}
		}
	}
	e.failed = append(e.failed, "could not save video")
	return ""
}

// renderDiscussion exports the full thread behind a classroom preview card.
func (e *skoolLessonExport) renderDiscussion(page *strings.Builder, group string, preview map[string]interface{}) {
	slug := jsonStr(preview, "name")
	if slug == "" {
		e.failed = append(e.failed, "missing linked post address")
		return
	}
	online := skoolWebBase + "/" + url.PathEscape(group) + "/" + url.PathEscape(slug)
	query := url.Values{"post": {slug}, "with-comments": {"false"}}
	address := skoolAPIBase + "/groups/" + url.PathEscape(group) + "/post-detail?" + query.Encode()
	data, err := e.app.skool.browser.get(address, false)
	post := jsonMap(jsonMap(data, "post_tree"), "post")
	if err != nil || post == nil {
		e.failed = append(e.failed, "could not fetch a linked post")
		page.WriteString("<p>" + skoolLink(online, "Open linked discussion on Skool") + "</p>")
		return
	}
	page.WriteString("<section><h2>Discussion</h2><p>" + skoolLink(online, "Open discussion on Skool") + "</p>")
	e.renderPost(page, post, true)
	meta := jsonMap(post, "metadata")
	if comments, _ := meta["comments"].(float64); comments > 0 {
		page.WriteString("<h3>Comments</h3>")
		count, err := e.renderComments(page, jsonStr(post, "id"), skoolField(post, "group_id", "groupId"))
		if err != nil {
			e.failed = append(e.failed, err.Error())
		} else if count < int(comments) {
			e.failed = append(e.failed, fmt.Sprintf("Skool showed %d of %d discussion comments", count, int(comments)))
		}
	}
	page.WriteString("</section>")
}

func (e *skoolLessonExport) renderComments(page *strings.Builder, postID, groupID string) (int, error) {
	seen := make(map[string]bool)
	err := skoolReadComments(postID, groupID, e.app.skool.browser.get, e.app.cancel.Load, func(node map[string]interface{}) {
		e.renderComment(page, node, seen)
	})
	return len(seen), err
}

func skoolReadComments(postID, groupID string, read func(string, bool) (map[string]interface{}, error),
	cancelled func() bool, consume func(map[string]interface{})) error {
	if postID == "" || groupID == "" {
		return fmt.Errorf("missing discussion ID")
	}
	base := skoolAPIBase + "/posts/" + url.PathEscape(postID) + "/comments?"
	values := url.Values{"group-id": {groupID}, "limit": {"25"}, "pinned": {"true"}}
	cursors := make(map[string]bool)
	for {
		if cancelled() {
			return fmt.Errorf("cancelled")
		}
		data, err := read(base+values.Encode(), false)
		if err != nil {
			return fmt.Errorf("could not fetch discussion comments")
		}
		tree := jsonMap(data, "post_tree")
		if tree == nil {
			return fmt.Errorf("Skool did not return the discussion comments")
		}
		for _, node := range jsonArray(tree, "children") {
			comment, _ := node.(map[string]interface{})
			consume(comment)
		}
		if pinned := jsonMap(data, "pinned_post_tree"); jsonStr(jsonMap(pinned, "post"), "id") != postID {
			consume(pinned)
		}
		next := jsonStr(data, "last")
		if next == "0" || next == "" || next == "null" {
			return nil
		}
		if cursors[next] {
			return fmt.Errorf("Skool repeated a discussion page")
		}
		cursors[next] = true
		values.Set("created-gt", next)
		values.Del("pinned")
	}
}

func (e *skoolLessonExport) renderComment(page *strings.Builder, node map[string]interface{}, seen map[string]bool) {
	post := jsonMap(node, "post")
	id := jsonStr(post, "id")
	if id == "" || seen[id] {
		return
	}
	seen[id] = true
	e.renderPost(page, post, false)
	for _, child := range jsonArray(node, "children") {
		comment, _ := child.(map[string]interface{})
		e.renderComment(page, comment, seen)
	}
	page.WriteString("</article>")
}

func (e *skoolLessonExport) renderPost(page *strings.Builder, post map[string]interface{}, root bool) {
	meta := jsonMap(post, "metadata")
	page.WriteString("<article>")
	if title := jsonStr(meta, "title"); title != "" {
		page.WriteString("<h3>" + html.EscapeString(title) + "</h3>")
	}
	user := jsonMap(post, "user")
	name := strings.TrimSpace(skoolField(user, "first_name", "firstName") + " " + skoolField(user, "last_name", "lastName"))
	if name != "" {
		page.WriteString("<p><strong>" + html.EscapeString(name) + "</strong></p>")
	}
	page.WriteString(e.renderDescription(jsonStr(meta, "content")))
	attachments := meta["attachments_data"]
	if attachments == nil {
		attachments = meta["attachmentsData"]
	}
	for _, attachment := range skoolObjects(attachments) {
		file := jsonMap(attachment, "metadata")
		if file == nil {
			file = attachment
		}
		address := skoolField(file, "src_read_url", "srcReadUrl", "read_url", "readUrl")
		contentType := skoolField(file, "src_content_type", "srcContentType", "content_type", "contentType")
		name := skoolField(file, "file_name", "fileName")
		if name == "" {
			name = "Attachment"
		}
		isImage := strings.HasPrefix(contentType, "image/")
		saved := e.saveAsset(address, name, contentType, "", isImage)
		if isImage && saved != "" {
			page.WriteString("<p><img src=\"" + html.EscapeString(saved) + "\" alt=\"" + html.EscapeString(name) + "\"></p>")
		} else {
			page.WriteString("<p>" + skoolLink(saved, name) + "</p>")
		}
	}
	videos := meta["video_links_data"]
	if videos == nil {
		videos = meta["videoLinksData"]
	}
	for i, video := range skoolObjects(videos) {
		address := skoolField(video, "url", "link", "video_link", "videoLink")
		if address == "" {
			continue
		}
		title := fmt.Sprintf("Discussion video %s %d", jsonStr(post, "id"), i+1)
		if saved := e.saveVideo(address, title, nil); saved != "" {
			page.WriteString("<p>" + skoolLink(saved, "Open local discussion video") + "</p>")
		}
	}
	if root {
		page.WriteString("</article>")
	}
}

func (e *skoolLessonExport) renderDescription(desc string) string {
	if desc == "" || desc == "false" {
		return ""
	}
	if !strings.HasPrefix(desc, "[v2]") {
		return "<p>" + e.renderPlainText(desc) + "</p>"
	}
	var nodes []interface{}
	if err := json.Unmarshal([]byte(desc[4:]), &nodes); err != nil {
		e.failed = append(e.failed, "invalid Skool rich text")
		return ""
	}
	var page strings.Builder
	for _, node := range nodes {
		if data, ok := node.(map[string]interface{}); ok {
			e.renderNode(&page, data)
		}
	}
	return page.String()
}

func (e *skoolLessonExport) renderPlainText(text string) string {
	var rendered strings.Builder
	end := 0
	for _, span := range skoolPlainLink.FindAllStringIndex(text, -1) {
		rendered.WriteString(html.EscapeString(text[end:span[0]]))
		link := strings.TrimRight(text[span[0]:span[1]], ".,);]")
		rendered.WriteString(e.renderAttachedLink(link, html.EscapeString(link)))
		end = span[0] + len(link)
	}
	rendered.WriteString(html.EscapeString(text[end:]))
	return rendered.String()
}

func (e *skoolLessonExport) renderAttachedLink(address, escapedLabel string) string {
	link := skoolWebURL(address)
	if link == nil {
		return escapedLabel
	}
	if skoolResourceExtension(address) != "" {
		name := filepath.Base(link.Path)
		saved := e.saveAsset(address, name, "", "", false)
		if saved != "" && skoolWebURL(saved) == nil {
			return skoolAnchor(skoolLocalURL(saved), escapedLabel)
		}
	}
	return skoolAnchor(address, escapedLabel)
}

func (e *skoolLessonExport) renderNode(page *strings.Builder, node map[string]interface{}) {
	attrs := jsonMap(node, "attrs")
	typ := jsonStr(node, "type")
	var tag string
	switch typ {
	case "paragraph":
		tag = "p"
	case "heading":
		tag = "h2"
		if level, _ := attrs["level"].(float64); level >= 1 && level <= 6 {
			tag = fmt.Sprintf("h%d", int(level))
		}
	case "unorderedList", "bulletList":
		tag = "ul"
	case "orderedList":
		tag = "ol"
	case "listItem":
		tag = "li"
	case "blockquote":
		tag = "blockquote"
	case "codeBlock":
		tag = "pre"
	case "hardBreak":
		page.WriteString("<br>")
		return
	case "horizontalRule":
		page.WriteString("<hr>")
		return
	case "image":
		src := skoolField(attrs, "originalSrc", "src")
		if src == "" {
			return
		}
		saved := e.saveAsset(src, "lesson image", "", "", true)
		if saved != "" {
			page.WriteString("<img src=\"" + html.EscapeString(saved) + "\" alt=\"" + html.EscapeString(jsonStr(attrs, "alt")) + "\">")
		}
		return
	case "file", "attachment":
		address := skoolField(attrs, "src", "href", "url", "readUrl")
		if address != "" {
			name := skoolField(attrs, "title", "name", "fileName")
			if name == "" {
				name = "Attachment"
			}
			mimeType := skoolField(attrs, "contentType", "mimeType")
			saved := e.saveAsset(address, name, mimeType, "", false)
			page.WriteString("<p>" + skoolLink(saved, name) + "</p>")
		}
		return
	case "video", "videoEmbed":
		address := skoolField(attrs, "src", "href", "url")
		if address != "" {
			id := sha256.Sum256([]byte(address))
			if path := e.saveVideo(address, fmt.Sprintf("Embedded video %x", id[:6]), nil); path != "" {
				page.WriteString("<p>" + skoolLink(path, "Open local embedded video") + "</p>")
			}
		}
		return
	case "text":
		text := html.EscapeString(jsonStr(node, "text"))
		for _, item := range jsonArray(node, "marks") {
			mark, _ := item.(map[string]interface{})
			switch jsonStr(mark, "type") {
			case "bold":
				text = "<strong>" + text + "</strong>"
			case "italic":
				text = "<em>" + text + "</em>"
			case "code":
				text = "<code>" + text + "</code>"
			case "strike":
				text = "<s>" + text + "</s>"
			case "link":
				href := jsonStr(jsonMap(mark, "attrs"), "href")
				text = e.renderAttachedLink(href, text)
			}
		}
		page.WriteString(text)
		return
	}
	if tag != "" {
		page.WriteString("<" + tag + ">")
	}
	for _, item := range jsonArray(node, "content") {
		if child, ok := item.(map[string]interface{}); ok {
			e.renderNode(page, child)
		}
	}
	if tag != "" {
		page.WriteString("</" + tag + ">")
	}
}
