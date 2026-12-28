package memory

import (
	"errors"
	"net/http"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/sanitize"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/sim"
)

// Routes are the /v1/memory routes (Node's routes/memory.js).
type Routes struct {
	Service    *Service
	Router     *httpapi.Router
	Namespaces *permissions.Namespaces
}

// fence is the namespace's actor and the caller, read before the route's
// access check that depends on the namespace (ReadTargetActor says why): in
// its own namespace the caller's id, read when the request was
// authenticated, else read now. The write checks both again under the
// folder-move lock.
func (rt *Routes) fence(r *http.Request, namespace string) (IngestFence, error) {
	a := httpapi.ActorOf(r)
	fence := IngestFence{Writer: &permissions.Writer{ActorID: a.ID, ActorName: a.Name}}
	if a.ID != 0 && a.Name == namespace {
		fence.NamespaceActorID = a.ID
		return fence, nil
	}
	id, err := ReadTargetActor(r.Context(), rt.Service.DB, namespace)
	if err != nil {
		return IngestFence{}, err
	}
	fence.NamespaceActorID = id
	return fence, nil
}

// Register adds the routes to the /v1 mux.
func (rt *Routes) Register(mux *httpapi.RawMux) {
	mux.Handle(http.MethodPost, "/memory/ingest", rt.Router.Route("memory", "ingest", rt.ingest))
	mux.Handle(http.MethodPost, "/memory/ingest/status", rt.Router.Route("memory", "ingest-status", rt.ingestStatus))
	mux.Handle(http.MethodPost, "/memory/search", rt.Router.Route("memory", "search", rt.search))
	mux.Handle(http.MethodPost, "/memory/cleanup", rt.Router.Route("memory", "cleanup", rt.cleanup))
	mux.Handle(http.MethodPost, "/memory/delete", rt.Router.Route("memory", "delete", rt.delete))
}

func (rt *Routes) ingest(w http.ResponseWriter, r *http.Request) error {
	f, ok := httpapi.BodyFields(r)
	if !ok {
		return httpapi.NoBody("namespace")
	}
	// Each field is sanitized before the required check, so one that cleans
	// down to "" counts as missing.
	sourceFile, sfOK := f.String("source_file")
	sourceFile = sanitize.Identifier(sourceFile)
	content, cOK := f.String("content")
	content = sanitize.Content(content)
	if !f.Truthy("namespace") || (sfOK && sourceFile == "") || !f.Truthy("source_file") || (cOK && content == "") || !f.Truthy("content") {
		return httpapi.BadRequest(w, "Required fields: namespace, source_file, content")
	}
	namespace, err := f.RequireString("namespace")
	if err != nil {
		return err
	}
	if !sfOK {
		return httpapi.NotString("source_file")
	}
	if !cOK {
		return httpapi.NotString("content")
	}

	if err := permissions.ValidateNamespace(namespace); err != nil {
		return err
	}
	a := httpapi.ActorOf(r)
	// The ingest checks the fence again under the folder-move lock.
	fence, err := rt.fence(r, namespace)
	if err != nil {
		return err
	}
	if err := rt.Namespaces.RequireAccess(r.Context(), a.ID, a.Name, namespace, permissions.Write); err != nil {
		return err
	}
	res, err := rt.Service.IngestFor(r.Context(), namespace, sourceFile, content, fence)
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, res)
}

func (rt *Routes) ingestStatus(w http.ResponseWriter, r *http.Request) error {
	f, ok := httpapi.BodyFields(r)
	if !ok {
		return httpapi.NoBody("namespace")
	}
	a := httpapi.ActorOf(r)
	if f.Truthy("namespace") {
		namespace, err := f.RequireString("namespace")
		if err != nil {
			return err
		}
		if err := permissions.ValidateNamespace(namespace); err != nil {
			return err
		}
		if err := rt.Namespaces.RequireAccess(r.Context(), a.ID, a.Name, namespace, permissions.Read); err != nil {
			return err
		}
		// Held to the namespace's account (permissions.ReadFence).
		fence, err := permissions.StartRead(r.Context(), rt.Service.DB, a.ID, a.Name, namespace)
		if err != nil {
			return err
		}
		res, err := rt.Service.Status(r.Context(), namespace)
		if err != nil {
			return err
		}
		if err := fence.Check(r.Context(), permissions.ReadItem{Namespace: namespace}); err != nil {
			return err
		}
		return httpapi.WriteJSON(w, http.StatusOK, res)
	}

	readable, all, err := rt.Namespaces.ReadableNamespaces(r.Context(), a.ID, a.Name)
	if err != nil {
		return err
	}
	// Held to the readable namespaces' accounts (permissions.ReadFence); a
	// wildcard reader (readable nil) reads every namespace.
	fence, err := permissions.StartRead(r.Context(), rt.Service.DB, a.ID, a.Name, readable...)
	if err != nil {
		return err
	}
	res, err := rt.Service.Status(r.Context(), "")
	if err != nil {
		return err
	}
	if all {
		if res.Files == nil {
			res.Files = []StatusFile{}
		}
		if err := fence.Check(r.Context(), statusReadItems(res.Files)...); err != nil {
			return err
		}
		return httpapi.WriteJSON(w, http.StatusOK, res)
	}
	allowed := map[string]bool{}
	for _, ns := range readable {
		allowed[ns] = true
	}
	filtered := StatusResult{Files: []StatusFile{}}
	for _, file := range res.Files {
		if allowed[file.Namespace] {
			filtered.Files = append(filtered.Files, file)
		}
	}
	if err := fence.Check(r.Context(), statusReadItems(filtered.Files)...); err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, filtered)
}

// statusReadItems is the namespace of each file an ingest status across
// namespaces returns, for permissions.ReadFence.
func statusReadItems(files []StatusFile) []permissions.ReadItem {
	items := make([]permissions.ReadItem, 0, len(files))
	for _, f := range files {
		items = append(items, permissions.ReadItem{Namespace: f.Namespace})
	}
	return items
}

func (rt *Routes) search(w http.ResponseWriter, r *http.Request) error {
	f, ok := httpapi.BodyFields(r)
	if !ok {
		return errors.New("Cannot read properties of undefined (reading 'query')")
	}
	query, qOK := f.String("query")
	query = sanitize.Content(query)
	// A slug prefix that is not a string was ignored in Node (searchMemory
	// tests typeof); one that sanitizes to "" is no filter.
	prefix := ""
	if p, isString := f.String("slug_prefix"); isString {
		prefix = sanitize.Identifier(p)
	}
	if !f.Truthy("query") || (qOK && query == "") {
		return httpapi.BadRequest(w, "Required field: query")
	}
	if !qOK {
		return httpapi.NotString("query")
	}

	limit, limitErr := jsutil.ToNumberE(f.Raw("limit"))
	in := SearchInput{Query: query, Limit: limit, LimitErr: limitErr, SlugPrefix: prefix}
	// Only a JSON true skips the stamp. Any other value is ignored, as a
	// slug_prefix of the wrong type is.
	in.NoAccessStamp = string(f.Raw("no_access_stamp")) == "true"
	if msg := villageScope(f, &in); msg != "" {
		return httpapi.BadRequest(w, msg)
	}
	a := httpapi.ActorOf(r)
	if f.Truthy("namespace") {
		namespace, err := f.RequireString("namespace")
		if err != nil {
			return err
		}
		in.Namespace = namespace
		if namespace != "*" {
			if err := permissions.ValidateNamespace(namespace); err != nil {
				return err
			}
			if err := rt.Namespaces.RequireAccess(r.Context(), a.ID, a.Name, namespace, permissions.Read); err != nil {
				return err
			}
		}
	}
	if in.wildcard() {
		readable, all, err := rt.Namespaces.ReadableNamespaces(r.Context(), a.ID, a.Name)
		if err != nil {
			return err
		}
		in.Readable = readable
		in.FilterReadable = !all
		in.ActorID = a.ID
	}
	// Held to the namespaces' accounts (permissions.ReadFence).
	fence, err := permissions.StartRead(r.Context(), rt.Service.DB, a.ID, a.Name, SearchNamespaces(in)...)
	if err != nil {
		return err
	}
	res, err := rt.Service.Search(r.Context(), in)
	if err != nil {
		return err
	}
	if err := fence.Check(r.Context(), SearchReadItems(in, res)...); err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, res)
}

// villageScope reads the two fields that keep a villager's notes about other
// villages apart from those of home (LLM-1548). "village" searches only what
// he knows of that village, "home_only": true only what is not about any.
// Without them nothing is filtered. A value that cannot be used is
// refused, with the message returned here: a search that ignored it would mix
// two people of one name, and nobody would see it.
func villageScope(f httpapi.Fields, in *SearchInput) string {
	switch raw := string(f.Raw("home_only")); raw {
	case "", "null", "false":
	case "true":
		in.HomeOnly = true
	default:
		return "home_only must be a boolean"
	}
	hasVillage := false
	if raw := string(f.Raw("village")); raw != "" && raw != "null" {
		hasVillage = true
		name, isString := f.String("village")
		if !isString {
			return "village must be a string"
		}
		name, err := sim.ParseVillageName(name)
		if err != nil {
			return "Invalid village: " + err.Error()
		}
		in.Village = sim.VillageSlug(name)
	}
	if !in.HomeOnly && !hasVillage {
		return ""
	}
	if in.HomeOnly && hasVillage {
		return "Give village or home_only, not both"
	}
	// The villages' folders are inside the villager's own, so with any other
	// prefix the filter would look in the wrong place and let them through.
	if raw := string(f.Raw("slug_prefix")); raw != "" && raw != "null" {
		prefix, isString := f.String("slug_prefix")
		if !isString || prefix != "" && sim.NormalizeSlugPrefix(prefix) != prefix {
			return "With village or home_only, slug_prefix must be a villager's folder, such as lewis-walker/"
		}
	}
	return ""
}

func (rt *Routes) cleanup(w http.ResponseWriter, r *http.Request) error {
	f, ok := httpapi.BodyFields(r)
	if !ok {
		return httpapi.NoBody("namespace")
	}
	valid, isArray := f.Array("valid_source_files")
	if !f.Truthy("namespace") || !isArray {
		return httpapi.BadRequest(w, "Required fields: namespace (string), valid_source_files (array)")
	}
	namespace, err := f.RequireString("namespace")
	if err != nil {
		return err
	}
	if err := permissions.ValidateNamespace(namespace); err != nil {
		return err
	}
	a := httpapi.ActorOf(r)
	fence, err := rt.fence(r, namespace)
	if err != nil {
		return err
	}
	if err := rt.Namespaces.RequireAccess(r.Context(), a.ID, a.Name, namespace, permissions.Delete); err != nil {
		return err
	}
	res, err := rt.Service.CleanupFor(r.Context(), namespace, valid, fence)
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, res)
}

func (rt *Routes) delete(w http.ResponseWriter, r *http.Request) error {
	f, ok := httpapi.BodyFields(r)
	if !ok {
		return httpapi.NoBody("namespace")
	}
	sourceFile, sfOK := f.String("source_file")
	sourceFile = sanitize.Identifier(sourceFile)
	if !f.Truthy("namespace") || !f.Truthy("source_file") || (sfOK && sourceFile == "") {
		return httpapi.BadRequest(w, "Required fields: namespace, source_file")
	}
	namespace, err := f.RequireString("namespace")
	if err != nil {
		return err
	}
	if !sfOK {
		return httpapi.NotString("source_file")
	}
	if err := permissions.ValidateNamespace(namespace); err != nil {
		return err
	}
	a := httpapi.ActorOf(r)
	fence, err := rt.fence(r, namespace)
	if err != nil {
		return err
	}
	if err := rt.Namespaces.RequireAccess(r.Context(), a.ID, a.Name, namespace, permissions.Delete); err != nil {
		return err
	}
	res, err := rt.Service.DeleteFor(r.Context(), namespace, sourceFile, fence)
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, res)
}
