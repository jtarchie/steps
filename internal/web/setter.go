package web

import (
	"context"
	"html/template"

	"github.com/jtarchie/steps/internal/store"
)

// setterView is the jobs page's "set by" and "renamed by", drawn whole here because both choose between three answers a template would spell out twice.
type setterView struct {
	Set     template.HTML
	Renamed template.HTML
}

// setterOf reads who set and renamed the pipeline; a failed read draws nothing rather than a guess.
func setterOf(ctx context.Context, loc *locale, st store.Revisions) *setterView {
	by, err := st.Provenance(ctx)
	if err != nil {
		return nil
	}

	who := loc.html("jobs.setter.unknown")
	if by.SetByKnown {
		who = setterTag(loc, by.SetBy)
	}

	view := &setterView{Set: loc.html("jobs.setby", who, agoTagIn(loc, by.SetAt))}

	if !by.RenamedAt.IsZero() {
		view.Renamed = loc.html("jobs.renamedby", setterTag(loc, by.RenamedBy), agoTagIn(loc, by.RenamedAt))
	}

	return view
}

// setterTag is the empty actor said as what it is: a daemon nobody had to sign in to.
func setterTag(loc *locale, stored string) template.HTML {
	if stored == "" {
		return loc.html("jobs.setter.open")
	}

	return loc.actorTag(stored)
}
