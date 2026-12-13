package notes

import (
	"net/http"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/memory"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
)

// Routes are the /v1/documents routes (Node's routes/documents.js). Node
// does not sanitize these fields, and neither does the port.
type Routes struct {
	Service    *Service
	Router     *httpapi.Router
	Namespaces *permissions.Namespaces
}

// Register adds the routes to the /v1 mux.
func (rt *Routes) Register(mux *httpapi.RawMux) {
	route := func(path, label string, fn httpapi.HandlerFunc) {
		mux.Handle(http.MethodPost, "/documents/"+path, rt.Router.Route("documents", label, fn))
	}
	route("save", "save", rt.save)
	route("list", "list", rt.list)
	route("read", "read", rt.read)
	route("delete", "delete", rt.delete)
	route("restore", "restore", rt.restore)
	route("edit", "edit", rt.edit)
	route("move", "move", rt.move)
	route("grep", "grep", rt.grep)
}

// access validates the namespace and checks the caller's grant on it.
func (rt *Routes) access(r *http.Request, namespace string, op permissions.Operation) error {
	if err := permissions.ValidateNamespace(namespace); err != nil {
		return err
	}
	a := httpapi.ActorOf(r)
	return rt.Namespaces.RequireAccess(r.Context(), a.ID, a.Name, namespace, op)
}

// startRead begins the caller's read fence (permissions.ReadFence says
// why) right before a read of namespaces; the route checks it after its
// read, before the answer goes out.
func (rt *Routes) startRead(r *http.Request, namespaces ...string) (*permissions.ReadFence, error) {
	a := httpapi.ActorOf(r)
	return permissions.StartRead(r.Context(), rt.Service.DB, a.ID, a.Name, namespaces...)
}

// fence is the Fence of a write on an existing note in namespace, read
// before the route's access check (Fence says why): in the caller's own
// namespace the caller's session actor id, else the namespace's actor read
// now (memory.ReadTargetActor), and the caller as the writer. The namespace
// is validated first, so an invalid one gets the same 400 as before,
// before any read.
func (rt *Routes) fence(r *http.Request, namespace string) (Fence, error) {
	if err := permissions.ValidateNamespace(namespace); err != nil {
		return Fence{}, err
	}
	a := httpapi.ActorOf(r)
	f := Fence{Writer: &permissions.Writer{ActorID: a.ID, ActorName: a.Name}}
	if a.ID != 0 && a.Name == namespace {
		f.NamespaceActorID = a.ID
		return f, nil
	}
	id, err := memory.ReadTargetActor(r.Context(), rt.Service.DB, namespace)
	if err != nil {
		return Fence{}, err
	}
	f.NamespaceActorID = id
	return f, nil
}

// requireStrings reads the named fields as strings, after the route's
// required check, in order.
func requireStrings(f httpapi.Fields, names ...string) ([]string, error) {
	out := make([]string, len(names))
	for i, n := range names {
		s, err := f.RequireString(n)
		if err != nil {
			return nil, err
		}
		out[i] = s
	}
	return out, nil
}

func allTruthy(f httpapi.Fields, names ...string) bool {
	for _, n := range names {
		if !f.Truthy(n) {
			return false
		}
	}
	return true
}

func (rt *Routes) save(w http.ResponseWriter, r *http.Request) error {
	f, ok := httpapi.BodyFields(r)
	if !ok {
		return httpapi.NoBody("namespace")
	}
	if !allTruthy(f, "namespace", "title", "content") {
		return httpapi.BadRequest(w, "Required fields: namespace, title, content")
	}
	v, err := requireStrings(f, "namespace", "title", "content")
	if err != nil {
		return err
	}
	in := SaveInput{Namespace: v[0], Title: v[1], Content: v[2]}
	if f.Truthy("slug") {
		if s, isString := f.String("slug"); isString {
			in.Slug = s
		} else {
			in.SlugNotString = true
		}
	}
	if in.CreatedBy, err = f.OptionalString("created_by"); err != nil {
		return err
	}
	// Only a JSON true turns upsert on.
	in.Upsert = string(f.Raw("upsert")) == "true"

	if err := permissions.ValidateNamespace(in.Namespace); err != nil {
		return err
	}
	// The namespace's actor (SaveInput.NamespaceActorID), before the access
	// check that depends on the namespace: in its own namespace the
	// caller's actor id, read when the request was authenticated; another
	// namespace's actor is read now (memory.ReadTargetActor says why). The
	// save checks it, and the caller's access (SaveInput.Writer), again
	// under the folder-move lock.
	a := httpapi.ActorOf(r)
	if a.ID != 0 && a.Name == in.Namespace {
		in.NamespaceActorID = a.ID
	} else {
		if in.NamespaceActorID, err = memory.ReadTargetActor(r.Context(), rt.Service.DB, in.Namespace); err != nil {
			return err
		}
	}
	in.Writer = &permissions.Writer{ActorID: a.ID, ActorName: a.Name}
	if err := rt.access(r, in.Namespace, permissions.Write); err != nil {
		return err
	}
	doc, err := rt.Service.Save(r.Context(), in)
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, doc)
}

func (rt *Routes) list(w http.ResponseWriter, r *http.Request) error {
	f, ok := httpapi.BodyFields(r)
	if !ok {
		return httpapi.NoBody("namespace")
	}
	if !f.Truthy("namespace") {
		return httpapi.BadRequest(w, "Required field: namespace")
	}
	namespace, err := f.RequireString("namespace")
	if err != nil {
		return err
	}
	// The limit is capped here, for clients only (ClientListLimit).
	in := ListInput{Namespace: namespace, Limit: ClientListLimit(f.Raw("limit")), Offset: f.Raw("offset"), IncludeDeleted: f.Truthy("include_deleted")}
	if in.Prefix, err = f.OptionalString("prefix"); err != nil {
		return err
	}

	if err := rt.access(r, namespace, permissions.Read); err != nil {
		return err
	}
	fence, err := rt.startRead(r, namespace)
	if err != nil {
		return err
	}
	res, err := rt.Service.List(r.Context(), in)
	if err != nil {
		return err
	}
	if err := fence.Check(r.Context(), permissions.ReadItem{Namespace: namespace}); err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, res)
}

// namespaceAndSlug handles the routes whose body is a namespace and a slug.
func namespaceAndSlug(w http.ResponseWriter, r *http.Request) (namespace, slug string, done bool, err error) {
	f, ok := httpapi.BodyFields(r)
	if !ok {
		return "", "", true, httpapi.NoBody("namespace")
	}
	if !allTruthy(f, "namespace", "slug") {
		return "", "", true, httpapi.BadRequest(w, "Required fields: namespace, slug")
	}
	v, err := requireStrings(f, "namespace", "slug")
	if err != nil {
		return "", "", true, err
	}
	return v[0], v[1], false, nil
}

func (rt *Routes) read(w http.ResponseWriter, r *http.Request) error {
	namespace, slug, done, err := namespaceAndSlug(w, r)
	if done {
		return err
	}
	f, _ := httpapi.BodyFields(r)
	if err := rt.access(r, namespace, permissions.Read); err != nil {
		return err
	}
	fence, err := rt.startRead(r, namespace)
	if err != nil {
		return err
	}
	item := permissions.ReadItem{Namespace: namespace}
	note, err := rt.Service.Read(r.Context(), namespace, slug)
	if err != nil {
		return fence.CheckNotFound(r.Context(), err, item)
	}
	if err := fence.Check(r.Context(), item); err != nil {
		return err
	}
	// Without offset or limit the content goes out whole, as before
	// pagination existed (the admin UI and memory-sync read it that way).
	page, err := PaginateContent(note.Content, f.Raw("offset"), f.Raw("limit"))
	if err != nil {
		return err
	}
	if page != nil {
		note.Content = page.Text
		note.TotalLines = &page.TotalLines
	}
	return httpapi.WriteJSON(w, http.StatusOK, note)
}

func (rt *Routes) delete(w http.ResponseWriter, r *http.Request) error {
	namespace, slug, done, err := namespaceAndSlug(w, r)
	if done {
		return err
	}
	fence, err := rt.fence(r, namespace)
	if err != nil {
		return err
	}
	if err := rt.access(r, namespace, permissions.Delete); err != nil {
		return err
	}
	res, err := rt.Service.DeleteFor(r.Context(), namespace, slug, nil, fence)
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, res)
}

func (rt *Routes) restore(w http.ResponseWriter, r *http.Request) error {
	namespace, slug, done, err := namespaceAndSlug(w, r)
	if done {
		return err
	}
	fence, err := rt.fence(r, namespace)
	if err != nil {
		return err
	}
	if err := rt.access(r, namespace, permissions.Write); err != nil {
		return err
	}
	res, err := rt.Service.RestoreFor(r.Context(), namespace, slug, fence)
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, res)
}

func (rt *Routes) edit(w http.ResponseWriter, r *http.Request) error {
	f, ok := httpapi.BodyFields(r)
	if !ok {
		return httpapi.NoBody("namespace")
	}
	newRaw := f.Raw("new_string")
	if !allTruthy(f, "namespace", "slug", "old_string") || newRaw == nil {
		return httpapi.BadRequest(w, "Required fields: namespace, slug, old_string, new_string")
	}
	v, err := requireStrings(f, "namespace", "slug", "old_string")
	if err != nil {
		return err
	}
	in := EditInput{Namespace: v[0], Slug: v[1], OldString: v[2], ReplaceAll: f.Truthy("replace_all")}
	// null passes the route's check and fails in the service, as in Node.
	if string(newRaw) != "null" {
		s, err := f.RequireString("new_string")
		if err != nil {
			return err
		}
		in.NewString = &s
	}

	if in.Fence, err = rt.fence(r, in.Namespace); err != nil {
		return err
	}
	if err := rt.access(r, in.Namespace, permissions.Write); err != nil {
		return err
	}
	res, err := rt.Service.Edit(r.Context(), in)
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, res)
}

func (rt *Routes) move(w http.ResponseWriter, r *http.Request) error {
	f, ok := httpapi.BodyFields(r)
	if !ok {
		return httpapi.NoBody("namespace")
	}
	if !allTruthy(f, "namespace", "slug", "new_slug") {
		return httpapi.BadRequest(w, "Required fields: namespace, slug, new_slug. Optional: new_namespace")
	}
	v, err := requireStrings(f, "namespace", "slug")
	if err != nil {
		return err
	}
	in := MoveInput{Namespace: v[0], Slug: v[1]}
	if s, isString := f.String("new_slug"); isString {
		in.NewSlug = s
	} else {
		in.NewSlugNotString = true
	}
	if in.NewNamespace, err = f.OptionalString("new_namespace"); err != nil {
		return err
	}

	if err := permissions.ValidateNamespace(in.Namespace); err != nil {
		return err
	}
	if in.NewNamespace != "" {
		if err := permissions.ValidateNamespace(in.NewNamespace); err != nil {
			return err
		}
	}
	// The target's and the source's actors, before the access checks (see
	// save and fence); the move checks them, and the caller's access to
	// both, again under the folder-move locks.
	a := httpapi.ActorOf(r)
	target := in.NewNamespace
	if target == "" {
		target = in.Namespace
	}
	targetFence, err := rt.fence(r, target)
	if err != nil {
		return err
	}
	in.TargetActorID = targetFence.NamespaceActorID
	// A rename in one namespace needs only the target's.
	if in.Namespace != target {
		sourceFence, err := rt.fence(r, in.Namespace)
		if err != nil {
			return err
		}
		in.SourceActorID = sourceFence.NamespaceActorID
	}
	in.Writer = &permissions.Writer{ActorID: a.ID, ActorName: a.Name}
	// Write, read and delete on the source (permissions.MoveSourceOps says
	// why), write on the target (to create).
	if err := rt.Namespaces.RequireAll(r.Context(), a.ID, a.Name, in.Namespace, permissions.MoveSourceOps...); err != nil {
		return err
	}
	if in.NewNamespace != "" && in.NewNamespace != in.Namespace {
		if err := rt.Namespaces.RequireAccess(r.Context(), a.ID, a.Name, in.NewNamespace, permissions.Write); err != nil {
			return err
		}
	}
	res, err := rt.Service.Move(r.Context(), in)
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, res)
}

func (rt *Routes) grep(w http.ResponseWriter, r *http.Request) error {
	f, ok := httpapi.BodyFields(r)
	if !ok {
		return httpapi.NoBody("pattern")
	}
	if !f.Truthy("pattern") {
		return httpapi.BadRequest(w, "Required field: pattern")
	}
	pattern, err := f.RequireString("pattern")
	if err != nil {
		return err
	}
	in := GrepInput{
		Pattern:       pattern,
		Limit:         f.Raw("limit"),
		ContextBefore: f.Raw("context_before"),
		ContextAfter:  f.Raw("context_after"),
		Context:       f.Raw("context"),
		Regex:         string(f.Raw("regex")) == "true",
	}
	if in.Namespace, err = f.OptionalString("namespace"); err != nil {
		return err
	}
	a := httpapi.ActorOf(r)
	if in.Namespace != "" && in.Namespace != "*" {
		if err := rt.access(r, in.Namespace, permissions.Read); err != nil {
			return err
		}
	} else {
		readable, all, err := rt.Namespaces.ReadableNamespaces(r.Context(), a.ID, a.Name)
		if err != nil {
			return err
		}
		in.Readable, in.FilterReadable = readable, !all
	}
	fence, err := rt.startRead(r, GrepNamespaces(in)...)
	if err != nil {
		return err
	}
	results, err := rt.Service.Grep(r.Context(), in)
	if err != nil {
		return err
	}
	if err := fence.Check(r.Context(), GrepReadItems(in, results)...); err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, struct {
		Results []GrepResult `json:"results"`
	}{results})
}
