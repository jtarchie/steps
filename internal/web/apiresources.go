package web

import (
	"context"
	"net/http"

	"github.com/labstack/echo/v5"

	"github.com/jtarchie/steps/internal/config"
	"github.com/jtarchie/steps/internal/store"
)

// ResourceJSON is one resource as a terminal lists it.
type ResourceJSON struct {
	Name string `json:"name"`
	Type string `json:"type"`
	// Image is what the type's check, in and out run from, its tag with the digest it last named; empty for a type on no image.
	Image string `json:"image,omitempty"`
	// State is failing, unchecked or ok, as the resources page has it.
	State string `json:"state"`
	// Version is the newest version a check reported, as recorded.
	Version string `json:"version,omitempty"`
}

func (s *Server) handleAPIResources(c *echo.Context) error {
	target := pipelineOf(c)
	ctx := c.Request().Context()

	checked, err := target.Store.CheckedResources(ctx)
	if err != nil {
		return echoError(err)
	}

	failing, err := target.Store.CheckErrors(ctx)
	if err != nil {
		return echoError(err)
	}

	cfg := target.Config()
	rows := resourceRows(cfg, checkedByName(checked), failingByName(target.unstalled(failing)))
	answer := make([]ResourceJSON, 0, len(rows))

	for _, row := range rows {
		image, err := typeImage(ctx, target.Store, cfg, row.Name)
		if err != nil {
			return echoError(err)
		}

		answer = append(answer, ResourceJSON{Name: row.Name, Type: row.Type, Image: image, State: row.State, Version: string(row.Checked.Version)})
	}

	//nolint:wrapcheck // as above
	return c.JSON(http.StatusOK, answer)
}

// typeImage is the image resource's type runs from, a looked-up tag as tag@digest once one is filed, so pinning it is a copy-paste.
func typeImage(ctx context.Context, st store.Versions, cfg *config.Config, resource string) (string, error) {
	image, hidden := cfg.ResourceTypeImage(resource)
	if hidden == "" {
		return image, nil
	}

	encoded, err := st.ResourceVersionsJSON(ctx, hidden)
	if err != nil || len(encoded) == 0 {
		return image, err //nolint:wrapcheck // the store names the resource
	}

	version, err := store.DecodeVersion(encoded[len(encoded)-1])
	if err != nil {
		return image, err //nolint:wrapcheck // names the version
	}

	digest, _ := version["digest"].(string)
	if digest == "" {
		return image, nil
	}

	return image + "@" + digest, nil
}
