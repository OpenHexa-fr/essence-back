package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/openhexa-fr/core/es"
	"github.com/openhexa-fr/core/models"

	"github.com/openhexa-fr/essence-back/internal/stations"
)

// search : recherche des stations-service par carburant disponible et rayon
// autour d'une position.
//
// Déclenche, si nécessaire, un rafraîchissement à la demande depuis le flux
// "instantané" (republié toutes les 10 min côté gouvernement) : la recherche en
// cours répond avec les données actuelles, mais garantit qu'une donnée trop
// ancienne ne le reste pas si des recherches ont lieu régulièrement.
func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	request, problems := parseSearch(r.URL.Query())
	if len(problems) > 0 {
		writeDetail(w, http.StatusUnprocessableEntity, problems)
		return
	}

	s.Refresher.TriggerIfStale()
	page, err := stations.Search(r.Context(), s.ES, s.Index, request.Params, request.SearchAfter, request.Size)
	if err != nil {
		internalError(w, r, err)
		return
	}

	response, err := models.FromPage[stations.Station](page)
	if err != nil {
		internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

// getByID retourne la fiche d'une station par son identifiant.
func (s *Server) getByID(w http.ResponseWriter, r *http.Request) {
	station, err := stations.GetByID(r.Context(), s.ES, s.Index, r.PathValue("station_id"))
	switch {
	case errors.Is(err, es.ErrNotFound):
		writeDetail(w, http.StatusNotFound, "Station introuvable")
	case err != nil:
		internalError(w, r, err)
	default:
		writeJSON(w, http.StatusOK, station)
	}
}

// Au-delà, les prix ne sont plus considérés comme à jour : la source en publie
// de nouveaux en continu.
const fraicheurMax = 24 * time.Hour

// domainStatus indique si les données de chaque domaine sont disponibles, et
// récentes (`a_jour`, à surveiller de l'extérieur).
type domainStatus struct {
	Stations bool `json:"stations"`
	AJour    bool `json:"a_jour"`
}

// status : route d'état de disponibilité des données.
//
// Utilisée par le frontend pour masquer un bandeau "synchronisation en cours"
// une fois que l'index stations a reçu au moins un document.
func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	page, err := stations.Search(r.Context(), s.ES, s.Index, stations.SearchParams{Tri: stations.SortRecent}, nil, 1)
	if err != nil {
		internalError(w, r, err)
		return
	}
	found, err := es.DecodeHits[stations.Station](page.Hits)
	if err != nil {
		internalError(w, r, err)
		return
	}
	status := domainStatus{Stations: len(found) > 0}
	if status.Stations && found[0].MiseAJour != nil {
		latest, err := time.Parse(time.RFC3339, *found[0].MiseAJour)
		status.AJour = err == nil && time.Since(latest) < fraicheurMax
	}
	writeJSON(w, http.StatusOK, status)
}
