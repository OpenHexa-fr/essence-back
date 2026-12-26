package api

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/openhexa-fr/core/httpx"
	"github.com/openhexa-fr/core/pagination"

	"github.com/openhexa-fr/essence-back/internal/stations"
)

const (
	defaultRadiusKm = 10.0
	defaultSize     = 20
	maxSize         = 1000
)

const floatMsg = "Input should be a valid finite number"

type searchRequest struct {
	Params      stations.SearchParams
	SearchAfter []any
	Size        int
}

// parseSearch lit et valide les paramètres de `GET /stations/search`.
func parseSearch(query url.Values) (searchRequest, []httpx.ValidationError) {
	var problems []httpx.ValidationError
	fail := func(name, msg, kind string) {
		problems = append(problems, httpx.ValidationError{Loc: []string{"query", name}, Msg: msg, Type: kind})
	}
	optionalFloat := func(name string) *float64 {
		raw := query.Get(name)
		if raw == "" {
			return nil
		}
		value, ok := httpx.ParseFloat(raw)
		if !ok {
			fail(name, floatMsg, "float_parsing")
			return nil
		}
		return &value
	}

	request := searchRequest{
		Params: stations.SearchParams{
			Carburant: query.Get("carburant"),
			Lat:       optionalFloat("lat"),
			Lon:       optionalFloat("lon"),
			RadiusKm:  defaultRadiusKm,
			PrixMax:   optionalFloat("prix_max"),
		},
		Size: defaultSize,
	}

	if radius := optionalFloat("radius_km"); radius != nil {
		if *radius <= 0 {
			fail("radius_km", "Input should be greater than 0", "greater_than")
		} else {
			request.Params.RadiusKm = *radius
		}
	}

	if raw := query.Get("tri"); raw != "" {
		if tri, ok := stations.ParseSort(raw); ok {
			request.Params.Tri = tri
		} else {
			fail("tri", "Input should be 'score', 'prix', 'distance' or 'recent'", "literal_error")
		}
	}

	if raw := query.Get("size"); raw != "" {
		value, err := strconv.Atoi(strings.TrimSpace(raw))
		switch {
		case err != nil:
			fail("size", "Input should be a valid integer, unable to parse string as an integer", "int_parsing")
		case value < 1 || value > maxSize:
			fail("size", fmt.Sprintf("Input should be between 1 and %d", maxSize), "value_error")
		default:
			request.Size = value
		}
	}

	// `cursor` est le curseur opaque renvoyé en `next_cursor`. `search_after`
	// (répétable, valeurs brutes en chaînes) reste accepté pour les anciens clients.
	if raw := query.Get("cursor"); raw != "" {
		values, err := pagination.DecodeCursor(raw)
		if err != nil {
			fail("cursor", err.Error(), "value_error")
		}
		request.SearchAfter = values
	} else {
		for _, value := range query["search_after"] {
			request.SearchAfter = append(request.SearchAfter, value)
		}
	}

	return request, problems
}
