// namespaceclasses.go — the request side of the console's namespace
// GROUPS: GET /api/v1/cluster/namespaces?q=… gains four optional
// parameters, all additive (a request without them answers exactly the
// keys and rows it always did):
//
//	class=<name>       only namespaces whose scope.class contains <name>
//	unclassified=true  only namespaces with no class at all (the Data group)
//	counts=true        also answer "counts" (every group's size) and
//	                   "total" (the size of the filtered set being paged)
//	tags=true          q also matches a part of a tag (scope.tags); without
//	                   it q matches names and ids only, so a program that
//	                   finds a namespace by its name gets no others
//
// A class is a label a PRODUCT writes into a namespace's scope
// ({"class": ["shared"]}); the core knows no product's class names. It is
// a DISPLAY grouping, never an access rule: the page and the counts are
// narrowed by exactly the tenant wall and the D-A10 viewer narrowing the
// plain ?q= search applies, because postgres.tenantNamespaceBase is the
// one WHERE clause all three are built on.
package api

import (
	"net/http"
	"strconv"
)

// maxClassLen bounds a class name in a request; products write short
// labels, and nothing longer can match anything worth listing.
const maxClassLen = 128

// classParams lists the group parameters, for hasClassParams.
var classParams = []string{"class", "unclassified", "counts", "tags"}

// classFilter is the parsed group parameters of one request.
type classFilter struct {
	class        string
	unclassified bool
	counts       bool
	tags         bool
}

// hasClassParams answers whether r names any group parameter at all.
func hasClassParams(r *http.Request) bool {
	q := r.URL.Query()
	for _, p := range classParams {
		if q.Has(p) {
			return true
		}
	}

	return false
}

// classFilterFromQuery parses and validates the group parameters, writing
// a 400 and answering false on a bad one. class and unclassified name two
// different groups, so asking for both is refused rather than guessed at.
func classFilterFromQuery(w http.ResponseWriter, r *http.Request) (classFilter, bool) {
	q := r.URL.Query()
	var f classFilter
	f.class = q.Get("class")
	if q.Has("class") && (f.class == "" || len(f.class) > maxClassLen) {
		writeError(w, http.StatusBadRequest, "class must be 1 to 128 characters")
		return f, false
	}

	var ok bool
	if f.unclassified, ok = boolParam(q.Get("unclassified")); !ok {
		writeError(w, http.StatusBadRequest, "unclassified must be true or false")
		return f, false
	}

	if f.counts, ok = boolParam(q.Get("counts")); !ok {
		writeError(w, http.StatusBadRequest, "counts must be true or false")
		return f, false
	}

	if f.tags, ok = boolParam(q.Get("tags")); !ok {
		writeError(w, http.StatusBadRequest, "tags must be true or false")
		return f, false
	}

	if f.class != "" && f.unclassified {
		writeError(w, http.StatusBadRequest, "class and unclassified name different groups: send one")
		return f, false
	}

	return f, true
}

// boolParam reads an optional boolean query parameter: absent is false.
func boolParam(v string) (bool, bool) {
	if v == "" {
		return false, true
	}

	b, err := strconv.ParseBool(v)
	return b, err == nil
}
