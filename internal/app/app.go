package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"apigo/internal/design"
	"apigo/internal/req"
	"apigo/internal/store"
	"apigo/internal/widgets"
	"apigo/internal/ws"

	"github.com/egoist/mygo/audio"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
)

// errNoCollection is what a tree action reports while the home window is
// the active one.
var errNoCollection = errors.New("没有激活的集合")

// errNoOpener is what showing a folder reports where no desktop can show it.
var errNoOpener = errors.New("当前环境不能打开文件夹")

// workspace is what a collection keeps open: its request tabs and the tab
// being edited.
type workspace struct {
	tabs   []*tab
	active int
}

// newWorkspace is the workspace a collection opens with: no request tabs at
// all, so the workspace shows what to do rather than an empty request. A tab
// opens when an interface is opened or a new one is started.
func newWorkspace() *workspace {
	return &workspace{}
}

// empty reports whether the workspace shows no request: the workspace pane
// says what to do in its place.
func (ws *workspace) empty() bool { return len(ws.tabs) == 0 }

// The limits a response body is read under, in megabytes: what the settings
// offer by default, and the smallest and largest it holds.
const (
	defaultResponseLimitMB = 100
	minResponseLimitMB     = 1
	maxResponseLimitMB     = 10240
)

// The limits a request is waited for under, in seconds: half an hour by
// default, and the smallest and largest the settings hold.
const (
	defaultTimeoutSeconds = 30 * 60
	minTimeoutSeconds     = 1
	maxTimeoutSeconds     = 24 * 60 * 60
)

// tab is one request of the tab strip: its own method, URL, parameters,
// headers, body and response, as Hoppscotch keeps one document per tab.
type tab struct {
	kind         kind
	collectionID string // the collection the request came from, if any
	path         string // the interface file it came from, "" when it has none
	folder       string // where a request that has no file yet is saved
	method       string
	url          string
	title        string
	reqTab       int

	params widgets.Params
	// pathParams are the values the {names} of the address are sent with: its
	// rows follow the address, so the reader fills in values, not names.
	pathParams widgets.Params
	headers    widgets.State
	form       widgets.State // the rows of form-data and x-www-form-urlencoded
	bodyType   string
	body       *editor.Buffer
	bodyEdit   editor.State

	loading  bool
	resp     *response
	respEdit editor.State
	// rawEdit shows the body as it came, where respEdit shows the preview of it.
	rawEdit editor.State
	// respTab is the pane of the response shown: the preview, the raw body, the
	// response headers, or the request headers.
	respTab int
	// cancel ends the request in flight, nil when none is.
	cancel context.CancelFunc
	// sentHeaders are the headers the last request went out with, which the
	// response pane lists.
	sentHeaders http.Header
	// sentURL is the address the last request went out to, its variables, its
	// baseurl and its path filled in: what the server saw, and what a response
	// names its file after.
	sentURL string
	// The response is shown by what it holds: a picture and a sound are drawn
	// from these, and anything else is offered as a file.
	view        responseBody
	picture     *ui.Bitmap
	pictureNote string
	audio       *audio.Player
	mediaErr    error // why a picture or a sound could not be shown

	saved     string // the request as it was written, for unsaved
	dirty     bool
	renaming  bool
	renameOld string

	// A socket request keeps its connection, the log of what it did, and how it
	// sends: the format of a message, whether the editor clears after sending,
	// and the subprotocol it asks for.
	conn        *ws.Conn
	connecting  bool
	socketLog   []wsEvent
	wsTab       int
	clearOnSend bool
	protocol    string
	msgFormat   string
	logFilter   string
	// logView is the one detail editor beside the log, and logIndex the event
	// it shows. logListPercent is the list's share when the detail is open.
	logView        *editor.State
	logIndex       int
	logListPercent float32
}

func newTab() *tab {
	t := &tab{kind: kindREST, method: "GET", title: "Untitled", bodyType: "json",
		clearOnSend: true, logIndex: -1, logListPercent: defaultLogListPercent}
	// A path takes its parameters from its address: the table reads them, and
	// the reader fills in the values.
	t.pathParams.Fixed = true
	t.body = editor.NewBuffer("")
	t.body.SetLanguage(editor.LanguageFor("body.json"))
	t.bodyEdit.Buffer = t.body
	t.bodyEdit.SoftWrap = true
	t.bodyEdit.Placeholder = "{\n  \"key\": \"value\"\n}"
	t.respEdit.Buffer = editor.NewBuffer("")
	t.respEdit.ReadOnly = true
	t.respEdit.SoftWrap = false
	t.rawEdit.Buffer = editor.NewBuffer("")
	t.rawEdit.ReadOnly = true
	t.rawEdit.SoftWrap = true
	return t
}

// startRename edits the tab's title in place.
func (t *tab) startRename() {
	t.renameOld, t.renaming = t.title, true
}

// commitRename keeps the edited title.
func (t *tab) commitRename() {
	if strings.TrimSpace(t.title) == "" {
		t.title = "Untitled"
	}
	t.renaming = false
	t.dirty = true
}

// commitTabRename keeps the edited title and renames the interface file the tab
// came from with it, so the tree, the strip and the disk say the same name. A
// tab that has no file yet keeps its title until it is saved.
func (a *app) commitTabRename(c *ui.Context, t *tab) {
	t.commitRename()
	if t.path == "" || t.collectionID == "" {
		return
	}
	old := t.path
	req, err := a.store.RenameRequest(t.collectionID, old, t.title)
	if err != nil {
		c.Toast("重命名失败：" + err.Error())
		return
	}
	t.title = req.Name
	a.retargetTabs(old, req.Path)
	t.markSaved()
}

// cancelRename puts the title back as it was.
func (t *tab) cancelRename() {
	t.title, t.renaming = t.renameOld, false
}

// snapshot is what a tab holds, as one string: saving writes it, and a tab
// whose request reads differently is unsaved.
func (t *tab) snapshot() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\x00%s\x00%s\x00%s\x00%s\x00", t.kind, t.method, t.url, t.title, t.bodyType)
	for _, r := range t.params.Rows {
		fmt.Fprintf(&b, "%v|%s|%s|%s\x00", r.Enabled, r.Key, r.Value, r.Description)
	}
	b.WriteString("\x01")
	for _, r := range t.pathParams.Rows {
		fmt.Fprintf(&b, "%v|%s|%s|%s\x00", r.Enabled, r.Key, r.Value, r.Description)
	}
	b.WriteString("\x01")
	for _, list := range [][]widgets.Row{t.headers.Rows, t.form.Rows} {
		for _, r := range list {
			fmt.Fprintf(&b, "%v|%s|%s|%s|%s\x00", r.Enabled, r.Key, r.Value, r.File, r.FileName)
		}
		b.WriteString("\x01")
	}
	b.WriteString(t.body.String())
	return b.String()
}

// markSaved remembers the request as it stands: what it holds is on disk now.
func (t *tab) markSaved() {
	t.saved, t.dirty = t.snapshot(), false
}

// unsaved reports whether the tab holds a request that is not on disk: one
// that has no file of its own yet, or one that changed since it was written.
func (t *tab) unsaved() bool {
	return t.path == "" || t.snapshot() != t.saved
}

// setBodyLanguage highlights the body buffer as the selected type reads it, and
// says how that type's body is written: a request's body, and a socket's
// message, read in the same editor.
func (t *tab) setBodyLanguage() {
	name, placeholder := "body.txt", "任意文本"
	switch t.bodyType {
	case "json", "graphql":
		name, placeholder = "body.json", "{\n  \"key\": \"value\"\n}"
		if t.bodyType == "graphql" {
			placeholder = "{\n  \"query\": \"{ pets { id } }\",\n  \"variables\": {}\n}"
		}
	case "xml":
		name, placeholder = "body.xml", "<note>\n  <to>you</to>\n</note>"
	case "html":
		name, placeholder = "body.html", "<p>任意文本</p>"
	case "binary":
		placeholder = "二进制消息暂不支持发送"
	}
	t.body.SetLanguage(editor.LanguageFor(name))
	t.bodyEdit.Placeholder = placeholder
}

// app is the state the window shows: the home window or the open
// collections, their request tabs, the panels around them, and the
// appearance. The view rebuilds from it every frame, so it holds data only,
// never elements.
type app struct {
	mode        design.Mode
	applied     design.Mode // the appearance last handed to the window
	systemDark  bool
	theme       *ui.Theme
	themeAccent string // the accent the theme was built with
	themeFont   string // the font list the theme was built with
	accent      string // the accent choice, "" for the default
	language    string // the interface language picked in the settings
	font        string // the interface font picked in the settings

	spaces map[string]*workspace
	open   []string // the open collections, in tab order
	active string   // the active collection, "" for the home window
	closed []string // recently closed collections, newest first

	search string
	// sidebarCollapsed folds the tree of a collection away, for the room a
	// narrow window needs.
	sidebarCollapsed bool
	kindFilter       kind // "" lists every kind
	envOpen          bool // the environment manager
	settingsOpen     bool
	envID            string
	envName          string
	envVars          widgets.State
	// envBaseURL is the prefix URL of the environment being edited, which the
	// manager shows on its own rather than as one of the rows.
	envBaseURL string
	// envEdits is how the environments stood when the manager opened: what a
	// cancel puts back.
	envEdits     []environment
	percent      float32 // share of the room the request pane takes
	methodOpen   bool
	filterOpen   bool
	kindMenuOpen bool
	moreOpen     bool
	envMenuOpen  bool

	collectionOpen bool   // the new-collection dialog
	collectionEdit string // the collection the dialog renames, "" for a new one
	collectionName string
	importDialog   importState      // the 导入项目 dialog
	question       confirm          // the question a dialog asks before an action
	where          folderQuestion   // the folder a dialog asks for
	foldersClosed  map[string]bool  // folders the tree shows collapsed
	menus          map[string]*bool // the popover menus open, by their key
	saveErr        string           // the interface write that failed, shown once
	languageOpen   bool             // the language menu of the settings
	// maxResponseMB is how much of a response the app reads, as the settings
	// edit it in megabytes, and timeoutSeconds how long it waits for one.
	maxResponseMB  float64
	timeoutSeconds float64

	// thumbs are the small pictures of uploaded files, by the collection and the
	// path each is kept at: a form asks for the same one every frame.
	thumbs map[string]*ui.Bitmap

	// autoUpdate makes the app look for a newer version at startup, off until
	// the reader turns it on. checkingUpdate and downloadingUpdate guard the
	// two network jobs. checkRelease and fetchUpdate are replaced by tests.
	autoUpdate         bool
	checkingUpdate     bool
	downloadingUpdate  bool
	updateNote         string
	updateToast        string
	updateDownloaded   int64
	updateDownloadSize int64
	checkRelease       func(ctx context.Context) (release, error)
	fetchUpdate        func(ctx context.Context, rel release, progress updateProgress) (string, error)

	// watched is the collection whose directory a watch follows, and
	// watchStop ends that watch.
	watched   string
	watchStop func()

	// missing holds the collections whose directory is gone: the list greys
	// them out and offers to take them off rather than opening what is not
	// there. listWatched says the watch of the collections directory was
	// tried, and listWatchStop ends it.
	missing       map[string]bool
	listWatched   bool
	listWatchStop func()

	store *dataStore

	// after schedules work on the window's thread. Tests leave it nil, and
	// the work then runs inline.
	after func(func())

	// opener shows a directory or starts a verified installer. main fills it
	// with mygo.Shell.OpenPath; quit leaves for that installer. Tests replace both.
	opener func(string) error
	quit   func()

	// baseDir is the default data directory, where the pointer to the one the
	// user picked is kept; main fills it, and chooseDir asks the desktop for
	// another one.
	baseDir   string
	chooseDir func() (string, error)

	// chooseFile asks the desktop for a file to upload. main fills it with the
	// file dialog; tests replace it.
	chooseFile func() (string, error)

	// fetchDoc reads the document an import names by URL. main leaves it nil
	// for the package's own read; tests replace it.
	fetchDoc func(ctx context.Context, url string) ([]byte, error)

	// chooseDoc asks the desktop for an OpenAPI/Swagger document. main fills it
	// with the file dialog; tests replace it.
	chooseDoc func() (string, error)

	// pickDownloadDir asks the desktop where a response body goes when the
	// reader downloads it: the downloads directory is where the dialog opens,
	// and "" when the reader cancels. main fills it; tests replace it.
	pickDownloadDir func() (string, error)

	// watch follows a collection's directory for the changes another program
	// makes in it. main fills it with mygo's watch; tests replace it.
	watch watchStarter
}

func newApp() *app {
	return &app{
		mode:           design.System,
		applied:        design.Mode(-1),
		accent:         design.DefaultAccent.Name,
		language:       languages[0],
		font:           design.FontFamily,
		percent:        55,
		maxResponseMB:  defaultResponseLimitMB,
		timeoutSeconds: defaultTimeoutSeconds,
		spaces:         map[string]*workspace{},
		store:          store.New(""),
	}
}

// space is the active collection's workspace, nil in the home window.
func (a *app) space() *workspace {
	if a.active == "" {
		return nil
	}
	ws := a.spaces[a.active]
	if ws == nil {
		ws = newWorkspace()
		a.spaces[a.active] = ws
	}
	return ws
}

// current is the request the panes edit, nil in the home window.
func (a *app) current() *tab {
	ws := a.space()
	if ws == nil || len(ws.tabs) == 0 {
		return nil
	}
	return ws.tabs[ws.active]
}

// openCollection opens a collection, creating its workspace on first use.
func (a *app) openCollection(id string) {
	if a.collectionIndex(id) < 0 {
		return
	}
	if _, ok := a.spaces[id]; !ok {
		a.spaces[id] = newWorkspace()
	}
	if !containsString(a.open, id) {
		a.open = append(a.open, id)
	}
	a.closed = removeString(a.closed, id)
	a.active = id
	// Opening a collection reads its files again: another program may have
	// changed them since it was last listed.
	a.reloadActive()
}

// reloadActive reads the open collection's files again, keeping the tabs that
// are open on them: an interface that went away leaves its tab a draft, so
// saving it again makes a new file rather than failing on a missing one.
func (a *app) reloadActive() {
	if a.active == "" {
		return
	}
	if err := a.store.ReloadCollection(a.active); err != nil {
		a.saveErr = "读取集合失败：" + err.Error()
		return
	}
	a.store.RemoveTempFiles(a.active)
	col := a.store.Collection(a.active)
	if col == nil {
		return
	}
	for _, t := range a.space().tabs {
		if t.path != "" && !store.TreeHasRequest(col.Root, t.path) {
			t.path = "" // the file went away: the tab is a draft again
		}
	}
}

// closeCollection closes a collection's workspace, writing its tabs back
// first; its interfaces stay on disk. The home window shows when no
// collection is open.
func (a *app) closeCollection(id string) {
	if ws := a.spaces[id]; ws != nil {
		for _, t := range ws.tabs {
			a.saveTab(t)
			a.dropTabMenu(t)
		}
	}
	a.forgetCollection(id)
}

// forgetCollection drops a collection's workspace, keeping the collection in
// the recently closed list.
func (a *app) forgetCollection(id string) {
	a.open = removeString(a.open, id)
	delete(a.spaces, id)
	a.closed = append([]string{id}, removeString(a.closed, id)...)
	if a.active == id {
		a.active = ""
		if len(a.open) > 0 {
			a.active = a.open[len(a.open)-1]
		}
	}
}

// closeOtherCollections closes every open collection but id.
func (a *app) closeOtherCollections(id string) {
	for _, other := range append([]string(nil), a.open...) {
		if other != id {
			a.closeCollection(other)
		}
	}
	a.openCollection(id)
}

// openHome shows the home window.
func (a *app) openHome() { a.active = "" }

// selectTab switches the workspace to a tab, writing the one being left
// back to its interface file.
func (a *app) selectTab(ws *workspace, i int) {
	if i == ws.active || i < 0 || i >= len(ws.tabs) {
		return
	}
	a.leaveTab(ws)
	ws.active = i
}

// leaveTab writes the active tab back before the workspace moves on.
func (a *app) leaveTab(ws *workspace) {
	if ws == nil || ws.active < 0 || ws.active >= len(ws.tabs) {
		return
	}
	a.saveTab(ws.tabs[ws.active])
}

// saveTab writes a tab's request back to the interface file it was opened
// from; a tab that never came from a file keeps nothing.
func (a *app) saveTab(t *tab) {
	if t == nil || t.path == "" || t.collectionID == "" {
		return
	}
	if err := a.store.UpdateRequest(t.collectionID, t.path, savedFromTab(t)); err != nil {
		a.saveErr = "接口保存失败：" + err.Error()
		return
	}
	t.markSaved()
}

// addTab opens an empty request after the active one.
func (a *app) addTab(ws *workspace) {
	a.openTab(ws, newTab(), ws.active+1)
}

// addTabOfKind opens an empty request of a kind after the active tab. A socket
// has no method and sends JSON, as one made in the tree's menu does.
func (a *app) addTabOfKind(ws *workspace, k kind) {
	t := newTab()
	t.kind, t.collectionID = k, a.active
	if k != kindREST {
		t.method, t.bodyType = "", "json"
		t.setBodyLanguage()
	}
	a.openTab(ws, t, ws.active+1)
}

// openTab puts t at position i of the workspace and shows it, writing back the
// tab it leaves when that is another one. An empty workspace takes the tab at
// its only place, whatever i asked for.
func (a *app) openTab(ws *workspace, t *tab, i int) {
	a.leaveTab(ws)
	if i > len(ws.tabs) {
		i = len(ws.tabs)
	}
	ws.tabs = append(ws.tabs, nil)
	copy(ws.tabs[i+1:], ws.tabs[i:])
	ws.tabs[i] = t
	ws.active = i
}

// duplicateTab opens a copy of the tab at i after it, as a new request that
// has no interface file of its own yet.
func (a *app) duplicateTab(ws *workspace, i int) {
	src := ws.tabs[i]
	dup := newTab()
	dup.kind, dup.collectionID = src.kind, src.collectionID
	dup.method, dup.url, dup.title = src.method, src.url, src.title
	dup.bodyType = src.bodyType
	dup.params.Rows = append([]widgets.Param(nil), src.params.Rows...)
	dup.pathParams.Rows = append([]widgets.Param(nil), src.pathParams.Rows...)
	dup.pathParams.Fixed = true
	dup.headers.Rows = append([]widgets.Row(nil), src.headers.Rows...)
	dup.form.Rows = append([]widgets.Row(nil), src.form.Rows...)
	dup.body.Set(src.body.String())

	a.openTab(ws, dup, i+1)
}

// closeTab closes the tab at i. Closing the last one leaves the workspace
// with no tab at all, so the pane says what to do again.
func (a *app) closeTab(ws *workspace, i int) {
	if i < 0 || i >= len(ws.tabs) {
		return
	}
	a.saveTab(ws.tabs[i])
	a.dropTabMenu(ws.tabs[i])
	ws.tabs = append(ws.tabs[:i], ws.tabs[i+1:]...)
	if i < ws.active {
		ws.active--
	}
	if ws.active >= len(ws.tabs) {
		ws.active = len(ws.tabs) - 1
	}
	if ws.empty() {
		ws.active = 0
	}
}

// closeOtherTabs closes every tab but the one at i.
func (a *app) closeOtherTabs(ws *workspace, i int) {
	if i < 0 || i >= len(ws.tabs) {
		return
	}
	for j, t := range ws.tabs {
		if j != i {
			a.saveTab(t)
			a.dropTabMenu(t)
		}
	}
	ws.tabs = []*tab{ws.tabs[i]}
	ws.active = 0
}

// closeTabAt closes the tab a pointer names, wherever it sits now.
func (a *app) closeTabAt(ws *workspace, t *tab) {
	if i := a.tabIndex(ws, t); i >= 0 {
		a.closeTab(ws, i)
	}
}

// closeTabsExcept closes every tab but the one a pointer names.
func (a *app) closeTabsExcept(ws *workspace, t *tab) {
	if i := a.tabIndex(ws, t); i >= 0 {
		a.closeOtherTabs(ws, i)
	}
}

// duplicateTabAt opens a copy of the tab a pointer names, after it.
func (a *app) duplicateTabAt(ws *workspace, t *tab) {
	if i := a.tabIndex(ws, t); i >= 0 {
		a.duplicateTab(ws, i)
	}
}

// dropTabMenu lets go of what a tab that is going away held: its menu, the
// picture or the sound of its response, and its socket.
func (a *app) dropTabMenu(t *tab) {
	delete(a.menus, requestTabMenuKey(t))
	if t != nil {
		t.stopAudio()
		t.picture = nil
		t.closeSocket()
	}
}

// newCollection creates a collection with its default environments and
// opens it.
func (a *app) newCollection(name string) error {
	if strings.TrimSpace(name) == "" {
		name = fmt.Sprintf("集合 %d", len(a.store.Collections)+1)
	}
	col, err := a.store.NewCollection(name)
	if err != nil {
		return err
	}
	// A collection makes the directory the list lives in: the watch of it is
	// worth another try when the data directory had none.
	a.listWatched = false
	a.openCollection(col.ID)
	return nil
}

// openCollectionModal asks for the name of a new collection.
func (a *app) openCollectionModal() {
	a.collectionEdit, a.collectionName = "", ""
	a.collectionOpen = true
}

// openRenameModal asks for the new name of a collection.
func (a *app) openRenameModal(id string) {
	i := a.collectionIndex(id)
	if i < 0 {
		return
	}
	a.collectionEdit, a.collectionName = id, a.store.Collections[i].Name
	a.collectionOpen = true
}

// openFolder shows a directory in the desktop's file manager.
func (a *app) openFolder(path string) error {
	if a.opener == nil {
		return errNoOpener
	}
	return a.opener(path)
}

// chooseDataDir asks the desktop for a directory and moves the app's data
// there, keeping the choice for the next run.
func (a *app) chooseDataDir(c *ui.Context) {
	if a.chooseDir == nil {
		c.Toast("当前环境不能选择目录")
		return
	}
	dir, err := a.chooseDir()
	if err != nil {
		c.Toast("选择目录失败：" + err.Error())
		return
	}
	if dir == "" {
		return // the dialog was cancelled
	}
	if err := a.useDataDir(dir); err != nil {
		c.Toast("切换数据目录失败：" + err.Error())
		return
	}
	c.Toast("数据目录已切换到 " + dir)
}

// staticScope is the collection a tab's uploaded files live in: the one the
// request came from, or the one whose workspace holds it before it is saved.
func (a *app) staticScope(t *tab) string {
	if t.collectionID != "" {
		return t.collectionID
	}
	return a.active
}

// formParts turns the form rows into the fields a request sends, resolving the
// file each one holds to the path the collection keeps it at.
func (a *app) formParts(t *tab, rows []widgets.Row) []formPart {
	scope := a.staticScope(t)
	parts := make([]formPart, 0, len(rows))
	for _, row := range rows {
		part := formPart{Key: row.Key, Value: row.Value}
		if row.File != "" && scope != "" {
			part.FilePath = a.store.StaticPath(scope, row.File)
			part.FileName = row.FileName
			if part.FileName == "" {
				part.FileName = filepath.Base(row.File)
			}
		}
		parts = append(parts, part)
	}
	return parts
}

// pickFormFile asks the desktop for a file and keeps it in the tab's
// collection, under static/<day>/<hash>. It returns the path the collection
// keeps it at and the name the file had, which the field records.
func (a *app) pickFormFile(c *ui.Context, t *tab) (string, string, error) {
	scope := a.staticScope(t)
	if scope == "" {
		c.Toast("先打开一个集合，再上传文件")
		return "", "", nil
	}
	if a.chooseFile == nil {
		c.Toast("当前环境不能选择文件")
		return "", "", nil
	}
	path, err := a.chooseFile()
	if err != nil {
		c.Toast("选择文件失败：" + err.Error())
		return "", "", nil
	}
	if path == "" {
		return "", "", nil // the dialog was cancelled
	}
	rel, err := a.store.ImportStatic(scope, path)
	if err != nil {
		c.Toast("保存文件失败：" + err.Error())
		return "", "", nil
	}
	return rel, filepath.Base(path), nil
}

// dropFormFile deletes a file a form field no longer holds.
func (a *app) dropFormFile(t *tab, rel string) {
	scope := a.staticScope(t)
	if scope == "" {
		return
	}
	if err := a.store.RemoveStatic(scope, rel); err != nil {
		a.saveErr = "删除旧文件失败：" + err.Error()
	}
}

// useDataDir reads the collections of another data directory, its
// environments and settings, and keeps the choice for the next run.
func (a *app) useDataDir(dir string) error {
	next := store.New(dir)
	if err := next.Load(); err != nil {
		return err
	}
	if err := store.RememberDir(a.baseDir, dir); err != nil {
		return err
	}
	a.store = next
	a.forgetEverything()
	a.applySettings()
	// The list of another directory: what it holds is what it can open.
	a.refreshMissing()
	a.listWatched = false
	if stop := a.listWatchStop; stop != nil {
		stop()
		a.listWatchStop = nil
	}
	return nil
}

// forgetEverything drops what the window held for the collections that were
// open, as reading another data directory leaves none of them.
func (a *app) forgetEverything() {
	a.spaces = map[string]*workspace{}
	a.open, a.closed, a.active = nil, nil, ""
	a.envOpen, a.envID, a.envName = false, "", ""
	a.foldersClosed, a.menus = nil, nil
	a.search, a.kindFilter = "", ""
}

// saveNewCollection creates the collection the dialog names, or renames the
// one the dialog was opened for.
func (a *app) saveNewCollection(c *ui.Context) {
	name := strings.TrimSpace(a.collectionName)
	if name == "" {
		return
	}
	editing := a.collectionEdit
	if editing != "" {
		if err := a.renameCollection(editing, name); err != nil {
			c.Toast("重命名集合失败：" + err.Error())
			return
		}
		a.collectionOpen, a.collectionName, a.collectionEdit = false, "", ""
		return
	}
	if err := a.newCollection(name); err != nil {
		c.Toast("新建集合失败：" + err.Error())
		return
	}
	a.collectionOpen, a.collectionName = false, ""
}

// renameCollection renames a collection and keeps whatever is open on it
// pointing at the new id.
func (a *app) renameCollection(id, name string) error {
	col, err := a.store.RenameCollection(id, name)
	if err != nil {
		return err
	}
	newID := col.ID
	if ws := a.spaces[id]; ws != nil && newID != id {
		delete(a.spaces, id)
		a.spaces[newID] = ws
		for _, t := range ws.tabs {
			if t.collectionID == id {
				t.collectionID = newID
			}
		}
	}
	a.open = renameInList(a.open, id, newID)
	a.closed = renameInList(a.closed, id, newID)
	if a.active == id {
		a.active = newID
	}
	return nil
}

// renameInList swaps an id for the one it was renamed to.
func renameInList(ids []string, from, to string) []string {
	for i, id := range ids {
		if id == from {
			ids[i] = to
		}
	}
	return ids
}

// deleteCollection takes a collection off the list, closing it when it is open.
// Its directory, interfaces and environments stay where they are: the next run
// reads hidden.yaml and leaves it out again.
func (a *app) deleteCollection(id string) error {
	if err := a.store.HideCollection(id); err != nil {
		return err
	}
	if a.active == id || containsString(a.open, id) {
		// The collection left the window, so its workspace is dropped without
		// writing its tabs back.
		a.forgetCollection(id)
	}
	return nil
}

// openRequest opens a saved request in its collection, in the tab that already
// shows it when there is one: a request has a single tab, and opening it again
// brings that tab forward rather than making another.
func (a *app) openRequest(collectionID string, r savedRequest) {
	a.openCollection(collectionID)
	ws := a.space()
	if r.Path != "" {
		if i := a.tabOfPath(ws, r.Path); i >= 0 {
			a.selectTab(ws, i)
			return
		}
	}
	t := newTab()
	t.kind = r.Kind
	if t.kind == "" {
		t.kind = kindREST
	}
	t.collectionID = collectionID
	t.title = r.Name
	if t.title == "" {
		t.title = "Untitled"
	}
	if r.Method != "" {
		t.method = r.Method
	}
	t.url = r.URL
	t.protocol = r.Protocol
	t.params.Rows = paramsFromSaved(r.Params)
	t.pathParams.Rows = paramsFromSaved(r.PathParams)
	t.pathParams.Fixed = true
	t.headers.Rows = rowsFromSaved(r.Headers)
	t.form.Rows = rowsFromSaved(r.Form)
	if r.BodyType != "" {
		t.bodyType = r.BodyType
		t.setBodyLanguage()
	}
	t.body.Set(r.Body)
	t.path, t.folder = r.Path, store.ParentPath(r.Path)
	t.markSaved()
	// The pane that holds something opens first: a request with parameters shows
	// them, one with only a body shows the body.
	t.reqTab = t.firstPaneWithData()

	a.openTab(ws, t, ws.active+1)
}

// firstPaneWithData is the first of the request's panes that holds what the
// request was configured with, the parameters when it has none: parameters,
// headers, then body.
func (t *tab) firstPaneWithData() int {
	if len(t.params.Enabled()) > 0 || len(t.pathParams.Enabled()) > 0 {
		return 0
	}
	if len(t.headers.Enabled()) > 0 {
		return 1
	}
	if t.body.Len() > 0 || len(t.form.Enabled()) > 0 {
		return 2
	}
	return 0
}

// addRequest opens a request of the given kind as a draft: nothing is written
// until it is saved with Ctrl+S, which asks where in the collection it goes,
// offering the folder the + that made it stands on.
func (a *app) addRequest(k kind, folderPath string) error {
	if a.active == "" {
		return errNoCollection
	}
	t := newTab()
	t.kind, t.collectionID, t.folder = k, a.active, folderPath
	if k != kindREST {
		// A socket sends messages rather than a request body, in JSON by default.
		t.method, t.bodyType = "", "json"
		t.setBodyLanguage()
	}
	ws := a.space()
	a.openTab(ws, t, ws.active+1)
	return nil
}

// newFolder adds a folder inside a folder of the active collection's tree,
// the 根目录 when folderPath is empty.
func (a *app) newFolder(folderPath string) error {
	col := a.store.Collection(a.active)
	if col == nil {
		return errNoCollection
	}
	parent := store.FindFolder(&col.Root, folderPath)
	if parent == nil {
		return fmt.Errorf("没有文件夹 %q", folderPath)
	}
	_, err := a.store.AddFolder(a.active, folderPath,
		fmt.Sprintf("分组 %d", len(parent.Folders)+1))
	return err
}

// saveCurrentToCollection writes the active request into a collection as an
// interface file of its own, at the top of the tree.
func (a *app) saveCurrentToCollection(collectionID string) error {
	t := a.current()
	if t == nil {
		return fmt.Errorf("没有激活的请求")
	}
	req, err := a.store.AddRequest(collectionID, "", t.title, savedFromTab(t))
	if err != nil {
		return err
	}
	t.collectionID, t.title, t.path, t.folder = collectionID, req.Name, req.Path, ""
	t.markSaved()
	return nil
}

// savedFromTab is the interface a tab's request stands for.
func savedFromTab(t *tab) savedRequest {
	req := savedRequest{
		Kind:       t.kind,
		Method:     t.method,
		URL:        t.url,
		Params:     paramsToSaved(t.params.Rows),
		PathParams: paramsToSaved(t.pathParams.Rows),
		Headers:    rowsToSaved(t.headers.Rows),
		BodyType:   t.bodyType,
		Protocol:   t.protocol,
	}
	// A file keeps what its format edits: the text of a code body, the rows of
	// an encoded one.
	if t.kind != kindREST {
		// A socket's message is the body it sends, in whatever format it reads.
		req.Body = t.body.String()
		return req
	}
	switch bodyFormatOf(t.bodyType).Edits {
	case editsRows:
		req.Form = rowsToSaved(t.form.Rows)
	case editsText:
		req.Body = t.body.String()
	}
	return req
}

// collectionIndex returns where a collection is kept, or -1.
func (a *app) collectionIndex(id string) int { return a.store.CollectionIndex(id) }

// collectionEnvironmentList is the ordered scope of the environment menus:
// the active collection's environments.
func (a *app) collectionEnvironments() []environment {
	if a.active == "" {
		return nil
	}
	return a.store.EnvironmentsFor(a.active)
}

// activeEnvironment is the environment the active collection sends with.
func (a *app) activeEnvironment() *environment {
	if a.active == "" {
		return nil
	}
	return a.store.ActiveEnvironment(a.active)
}

// openEnvManager shows the environments of the active collection.
func (a *app) openEnvManager() {
	a.envOpen = true
	// What the manager changes waits for its save: a cancel puts this back.
	a.envEdits = a.store.CloneEnvironments()
	envs := a.collectionEnvironments()
	if len(envs) == 0 {
		a.editEnvironment("")
		return
	}
	id := envs[0].ID
	if active := a.store.ActiveEnvironment(a.active); active != nil {
		id = active.ID
	}
	a.editEnvironment(id)
}

// editEnvironment loads an environment's variables for editing: its prefix URL
// on its own, and the rows beside it.
func (a *app) editEnvironment(id string) {
	a.envID = id
	env := a.store.Environment(id)
	if env == nil {
		a.envName, a.envVars, a.envBaseURL = "", widgets.State{}, ""
		return
	}
	a.envName = env.Name
	prefix, rows := baseURLOf(env.Vars)
	a.envBaseURL = prefix
	a.envVars = widgets.State{Rows: rowsFromSaved(rows), Compact: true}
}

// saveEnvEdits keeps what the environment manager changed: the variables of
// the environment being edited, its prefix URL, its name, and which one is
// active, all of it written in one go. It is the save button's work.
func (a *app) saveEnvEdits(c *ui.Context) {
	// 保存按钮在空名下是禁用的，这里兜底其他入口。
	if a.envNameEmpty() {
		c.Toast("名称不能为空")
		return
	}
	// The name reaches the environment, and its file, only here: typing in
	// the field leaves the list alone. NameEnvironment also settles a name
	// another environment already holds, as "测试 2".
	env := a.store.Environment(a.envID)
	if env != nil {
		a.envName = a.store.NameEnvironment(a.envID, a.envName)
		env.Vars = withBaseURL(a.envBaseURL, rowsToSaved(a.envVars.Rows))
	}
	if err := a.store.SaveEnvironments(); err != nil {
		c.Toast("保存环境失败：" + err.Error())
		return
	}
	a.envEdits = nil
	a.envOpen = false
	c.Toast("环境已保存")
}

// discardEnvEdits puts the environments back as they stood when the manager
// opened: what it changed without saving is forgotten.
func (a *app) discardEnvEdits() {
	if a.envEdits == nil {
		return
	}
	a.store.RestoreEnvironments(a.envEdits)
	a.envEdits = nil
	if a.store.Environment(a.envID) != nil {
		a.editEnvironment(a.envID)
		return
	}
	id := ""
	if active := a.store.ActiveEnvironment(a.active); active != nil {
		id = active.ID
	}
	a.editEnvironment(id)
}

// resolvedMode is the palette to draw with: System resolves to the
// desktop's appearance as last seen.
func (a *app) resolvedMode() design.Mode {
	if a.mode != design.System {
		return a.mode
	}
	if a.systemDark {
		return design.Dark
	}
	return design.Light
}

// accent is the accent choice in use.
func (a *app) accentColor() design.Accent { return design.AccentByName(a.accent) }

// applySettings takes the appearance, accent, language, font, response limit
// and update choice the last run kept.
func (a *app) applySettings() {
	s := a.store.Settings
	a.mode = design.ParseMode(s.Mode)
	if s.Accent != "" {
		a.accent = s.Accent
	}
	if s.Language != "" {
		a.language = s.Language
	}
	a.font = design.FontFamily
	if s.Font != "" {
		a.font = s.Font
	}
	a.maxResponseMB = float64(responseLimitMB(s.MaxResponseMB))
	a.timeoutSeconds = float64(requestTimeoutSeconds(s.TimeoutSeconds))
	a.autoUpdate = s.AutoUpdate
	a.applied = design.Mode(-1) // the theme is built again with them
}

// rememberSettings keeps the appearance, accent, language, font, response
// limit, request timeout and update choice for the next run.
func (a *app) rememberSettings() error {
	a.store.Settings = settings{
		Mode:           a.mode.Key(),
		Accent:         a.accent,
		Language:       a.language,
		Font:           a.font,
		MaxResponseMB:  int(math.Round(a.maxResponseMB)),
		TimeoutSeconds: int(math.Round(a.timeoutSeconds)),
		AutoUpdate:     a.autoUpdate,
	}
	return a.store.SaveSettings()
}

// responseLimit is how much of a response the app reads, in bytes.
func (a *app) responseLimit() int64 {
	return int64(responseLimitMB(int(math.Round(a.maxResponseMB)))) << 20
}

// responseLimitMB is a cap in megabytes, the default when it is not a number
// the settings can hold.
func responseLimitMB(mb int) int {
	if mb < minResponseLimitMB {
		return defaultResponseLimitMB
	}
	return min(mb, maxResponseLimitMB)
}

// requestTimeout is how long a request is waited for: the seconds the settings
// hold, the default when they hold none.
func (a *app) requestTimeout() time.Duration {
	return time.Duration(a.timeoutSeconds * float64(time.Second))
}

// requestTimeoutSeconds is a request timeout in seconds, the default when it is
// not a number the settings can hold.
func requestTimeoutSeconds(seconds int) int {
	if seconds < minTimeoutSeconds {
		return defaultTimeoutSeconds
	}
	return min(seconds, maxTimeoutSeconds)
}

// palette returns the colors of this frame.
func (a *app) palette() design.Palette {
	return design.PaletteFor(a.resolvedMode(), a.accentColor())
}

// themeFor is the theme the window draws with: the palette in use, so buttons,
// inputs and scroll bars take the app's own colors rather than MyGo's default
// ones. A window that follows the desktop takes the desktop's appearance as it
// stands when the window opens; MyGo cannot hand a window back to the
// desktop's own theme once SetTheme replaced it, so following ends there and
// the next start picks up a change.
func (a *app) themeFor(c *ui.Context) *ui.Theme {
	if a.applied == design.Mode(-1) {
		a.systemDark = c.Theme().Dark
	}
	target := a.resolvedMode()
	accent := a.accentColor()
	font := design.FontWithFallback(a.font)
	if a.theme == nil || a.applied != target || a.themeAccent != accent.Name || a.themeFont != font {
		a.theme = design.ThemeWithFont(target, accent, a.font)
		a.applied, a.themeAccent, a.themeFont = target, accent.Name, font
	}
	return a.theme
}

// send resolves the active tab's variables, builds its request and sends
// it off the UI thread, keeping the response for the tab it came from. A
// JSON body is sent only once it parses, so the editor's text reaches the
// server as written.
func (a *app) send(c *ui.Context) {
	t := a.current()
	if t == nil || t.loading {
		return
	}
	if t.kind != kindREST {
		c.Toast(store.KindName(t.kind) + " 请求尚未实现")
		return
	}
	if t.bodyType == "json" || t.bodyType == "graphql" {
		if _, err := indentJSON(t.body.String()); err != nil {
			c.Toast("请求体不是合法 JSON：" + err.Error())
			return
		}
	}
	vars := a.store.VarsFor(a.active)
	url, missing := a.targetURL(t)
	pathValues, missingValues := a.pathValues(t, vars)
	url, unfilled := req.FillPath(url, pathValues)
	if len(unfilled) > 0 {
		c.Toast("路径参数未填：" + strings.Join(unfilled, "、"))
		return
	}
	params, missingParams := req.ResolveRows(paramRows(t.params.Enabled()), vars)
	headers, missingHeaders := req.ResolveRows(t.headers.Enabled(), vars)
	form, missingForm := req.ResolveRows(t.form.Enabled(), vars)
	body, missingBody := req.ResolveVars(t.body.String(), vars)
	missing = req.Dedupe(append(append(append(append(append(missing, missingValues...),
		missingParams...), missingHeaders...), missingForm...), missingBody...))
	if len(missing) > 0 {
		c.Toast(missingText(missing))
		return
	}
	built, err := req.BuildRequest(req.Spec{
		Method:   t.method,
		RawURL:   url,
		Params:   params,
		Headers:  headers,
		BodyType: t.bodyType,
		Body:     body,
		Form:     a.formParts(t, form),
	})
	if err != nil {
		c.Toast(err.Error())
		return
	}
	t.loading, t.resp = true, nil
	t.sentHeaders = built.Header.Clone()
	t.sentURL = url
	limit := a.responseLimit()
	// The settings say how long a request is waited for: a server that never
	// answers gives its tab back when the deadline passes.
	ctx, cancel := context.WithTimeout(context.Background(), a.requestTimeout())
	t.cancel = cancel
	if a.after == nil {
		// No window to hand the work to: the test runs it here.
		res := req.Execute(ctx, built, limit)
		cancel()
		a.apply(t, prepareResponse(res))
		return
	}
	// The request and what its body looks like are worked out on this goroutine:
	// a server that never answers holds only its own tab, and the window keeps
	// drawing and sending.
	go func() {
		defer cancel()
		sh := prepareResponse(req.Execute(ctx, built, limit))
		a.after(func() { a.apply(t, sh) })
	}()
}

// cancelSend stops the request of a tab, if it is waiting for one: the pane
// shows the cancelled request rather than the answer that may still come.
func (a *app) cancelSend(t *tab) {
	if t == nil || t.cancel == nil {
		return
	}
	t.cancel()
}

// apply puts a response into its tab, on the window's thread: what it holds,
// and the text the editor shows.
func (a *app) apply(t *tab, sh *shown) {
	t.dropResponse()
	t.cancel = nil
	res := sh.res
	t.resp, t.loading = res, false
	if res == nil {
		return
	}
	if res.Err != nil {
		t.rawEdit.Buffer.Set("")
		return
	}
	t.view, t.picture, t.pictureNote, t.mediaErr = sh.view, sh.picture, sh.pictureNote, sh.mediaErr
	t.audio = sh.audio
	t.rawEdit.Buffer.Set(rawBodyText(res))
	if sh.view != bodyText {
		return // a picture, a sound or a file: the editor has nothing to show
	}
	t.respEdit.Buffer.SetLanguage(sh.lang)
	t.respEdit.Buffer.Set(sh.text)
}

// showResponse works out what a response looks like and puts it in the tab on
// this thread: a test or a shot makes a response rather than waiting for one.
func (a *app) showResponse(t *tab, res *response) {
	a.apply(t, prepareResponse(res))
}

// languageForResponse is the syntax a response is shown in, by what the server
// says it holds: JSON when the server says so or the body parses as JSON, XML
// and HTML for the markup types, and the plain text editor for anything else.
func languageForResponse(contentType, body string) *editor.Language {
	if isJSON(contentType, body) {
		return editor.LanguageNamed("JSON")
	}
	kind := mediaType(contentType)
	switch {
	case kind == "text/html":
		return editor.LanguageNamed("HTML")
	case strings.Contains(kind, "xml"):
		return editor.LanguageNamed("XML")
	case kind == "text/css":
		return editor.LanguageNamed("CSS")
	case kind == "text/javascript", kind == "application/javascript":
		return editor.LanguageNamed("JavaScript")
	case kind == "text/markdown":
		return editor.LanguageNamed("Markdown")
	case kind == "application/yaml", kind == "text/yaml":
		return editor.LanguageNamed("YAML")
	case kind == "application/sql":
		return editor.LanguageNamed("SQL")
	}
	return nil // plain text: the editor with no syntax of its own
}

// prettyResponse indents a JSON body, keeping it as it came when it does not
// parse.
func prettyResponse(body string) string {
	if pretty, err := indentJSON(body); err == nil {
		return pretty
	}
	return body
}

// formatBody rewrites the active tab's body with two-space indentation.
func (a *app) formatBody(c *ui.Context) {
	t := a.current()
	if t == nil {
		return
	}
	pretty, err := indentJSON(t.body.String())
	if err != nil {
		c.Toast("请求体不是合法 JSON：" + err.Error())
		return
	}
	t.body.Set(pretty)
}

// indentJSON re-indents JSON text with two spaces, keeping its keys' order.
func indentJSON(text string) (string, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return "", nil
	}
	var out bytes.Buffer
	if err := json.Indent(&out, []byte(trimmed), "", "  "); err != nil {
		return "", err
	}
	return out.String(), nil
}

// isJSON reports whether a response is JSON: by its content type, or by
// parsing when the server sent none it can be trusted for.
func isJSON(contentType, body string) bool {
	if strings.Contains(strings.ToLower(contentType), "json") {
		return json.Valid([]byte(body))
	}
	if contentType != "" {
		return false
	}
	return json.Valid([]byte(body))
}

// paramsFromSaved turns stored parameters into the rows a parameters table
// edits, with what each is for.
func paramsFromSaved(rows []savedRow) []widgets.Param {
	out := make([]widgets.Param, 0, len(rows))
	for _, r := range rows {
		out = append(out, widgets.Param{
			Enabled: r.Enabled, Key: r.Key, Value: r.Value,
			Description: r.Description,
		})
	}
	return out
}

// paramsToSaved turns edited parameters into stored ones, leaving out the
// empty rows that only give room to type.
func paramsToSaved(rows []widgets.Param) []savedRow {
	out := make([]savedRow, 0, len(rows))
	for _, r := range rows {
		if r.Key == "" && r.Value == "" {
			continue
		}
		out = append(out, savedRow{
			Enabled: r.Enabled, Key: r.Key, Value: r.Value,
			Description: r.Description,
		})
	}
	return out
}

// paramRows turns parameters into the key/value rows a request is built from.
func paramRows(rows []widgets.Param) []widgets.Row {
	out := make([]widgets.Row, 0, len(rows))
	for _, r := range rows {
		out = append(out, widgets.Row{Enabled: r.Enabled, Key: r.Key, Value: r.Value})
	}
	return out
}

// rowsFromSaved turns stored rows into the rows a key/value list edits,
// with the empty row that ends it.
func rowsFromSaved(rows []savedRow) []widgets.Row {
	out := make([]widgets.Row, 0, len(rows)+1)
	for _, r := range rows {
		out = append(out, widgets.Row{
			Enabled: r.Enabled, Key: r.Key, Value: r.Value,
			File: r.File, FileName: r.FileName,
		})
	}
	return append(out, widgets.Row{Enabled: true})
}

// rowsToSaved turns edited rows into stored ones, leaving out the empty
// rows that only give room to type.
func rowsToSaved(rows []widgets.Row) []savedRow {
	out := make([]savedRow, 0, len(rows))
	for _, r := range rows {
		if r.Key == "" && r.Value == "" && r.File == "" {
			continue
		}
		out = append(out, savedRow{
			Enabled: r.Enabled, Key: r.Key, Value: r.Value,
			File: r.File, FileName: r.FileName,
		})
	}
	return out
}

func containsString(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

func removeString(list []string, want string) []string {
	out := list[:0]
	for _, item := range list {
		if item != want {
			out = append(out, item)
		}
	}
	return out
}
