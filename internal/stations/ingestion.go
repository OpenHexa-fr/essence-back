package stations

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/elastic/go-elasticsearch/v9"

	"github.com/openhexa-fr/core/es"
)

// Ingestion des prix carburants (source data.economie.gouv.fr) dans Elasticsearch.
//
// Reprend la logique du client gouvernemental du projet Pump-price
// (https://github.com/Draclest/Pump-price, `app/services/gov_client.py`) : le
// flux "instantané v2" expose un enregistrement JSON par station avec les prix
// déjà aplatis par carburant (`gazole_prix`, `sp95_prix`, ...) et les
// coordonnées en degrés décimaux, contrairement au flux ZIP/XML
// `donnees.roulez-eco.fr` utilisé auparavant, qui exigeait un rescaling manuel
// des coordonnées et une conversion de format de date non-ISO.

var fuelKeys = []string{"sp95", "sp98", "e10", "e85", "gazole", "gplc"}

const fetchTimeout = 90 * time.Second

// Record est un enregistrement brut du flux : un objet JSON, nombres en json.Number.
type Record = map[string]any

// FetchRecords télécharge l'export JSON du flux instantané depuis `sourceURL`.
func FetchRecords(ctx context.Context, sourceURL string) ([]Record, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, sourceURL, nil)
	if err != nil {
		return nil, err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return nil, fmt.Errorf("stations: %s a répondu %d", sourceURL, response.StatusCode)
	}
	return decodeRecords(response.Body)
}

// decodeRecords lit un export : soit une liste d'enregistrements, soit un
// objet portant la liste sous la clé `results`.
func decodeRecords(body io.Reader) ([]Record, error) {
	payload, err := io.ReadAll(body)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()

	if trimmed := bytes.TrimLeft(payload, " \t\r\n"); len(trimmed) > 0 && trimmed[0] == '{' {
		var wrapper struct {
			Results []Record `json:"results"`
		}
		if err := decoder.Decode(&wrapper); err != nil {
			return nil, fmt.Errorf("stations: export illisible : %w", err)
		}
		return wrapper.Results, nil
	}

	var records []Record
	if err := decoder.Decode(&records); err != nil {
		return nil, fmt.Errorf("stations: export illisible : %w", err)
	}
	return records, nil
}

// truthy reproduit la valeur de vérité Python, sur laquelle repose le parsing
// historique (`record.get("id") or ""`, `if maj and ...`).
func truthy(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case string:
		return v != ""
	case bool:
		return v
	case json.Number:
		f, err := v.Float64()
		return err != nil || f != 0
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	}
	return true
}

func pyText(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case json.Number:
		return v.String()
	case bool:
		if v {
			return "True"
		}
		return "False"
	}
	return fmt.Sprint(value)
}

// toFloat reproduit `float(value)` : nombres, chaînes numériques, booléens.
func toFloat(value any) (float64, error) {
	switch v := value.(type) {
	case json.Number:
		return v.Float64()
	case string:
		return strconv.ParseFloat(strings.TrimSpace(v), 64)
	case bool:
		if v {
			return 1, nil
		}
		return 0, nil
	}
	return 0, fmt.Errorf("valeur non numérique : %v", value)
}

// recordStationID retourne l'identifiant de la station, vide s'il est absent.
func recordStationID(record Record) string {
	if id := record["id"]; truthy(id) {
		return strings.TrimSpace(pyText(id))
	}
	return ""
}

// parseLocation retourne la position {lat, lon} de la station, ou nil si
// elle est absente.
func parseLocation(record Record) (any, error) {
	geom, ok := record["geom"].(map[string]any)
	if !ok {
		return nil, nil
	}
	latitude, longitude := geom["lat"], geom["lon"]
	if latitude == nil || longitude == nil {
		return nil, nil
	}
	lat, err := toFloat(latitude)
	if err != nil {
		return nil, err
	}
	lon, err := toFloat(longitude)
	if err != nil {
		return nil, err
	}
	return map[string]any{"lat": lat, "lon": lon}, nil
}

// parseRecord convertit un enregistrement en document indexable, ou (nil, nil)
// si la station n'a pas d'identifiant.
func parseRecord(record Record) (es.Document, error) {
	stationID := recordStationID(record)
	if stationID == "" {
		return nil, nil
	}

	location, err := parseLocation(record)
	if err != nil {
		return nil, err
	}

	prices := map[string]float64{}
	var miseAJour *string
	for _, fuel := range fuelKeys {
		if value := record[fuel+"_prix"]; value != nil {
			price, err := toFloat(value)
			if err != nil {
				return nil, err
			}
			prices[fuel] = price
		}
		if maj := record[fuel+"_maj"]; truthy(maj) {
			text, ok := maj.(string)
			if !ok {
				return nil, fmt.Errorf("date de mise à jour non textuelle : %v", maj)
			}
			if miseAJour == nil || text > *miseAJour {
				miseAJour = &text
			}
		}
	}

	document := es.Document{
		"_id":         es.MakeDocumentID(stationID),
		"station_id":  stationID,
		"adresse":     record["adresse"],
		"ville":       record["ville"],
		"code_postal": record["cp"],
		"location":    location,
		// Le flux JSON publie déjà des dates ISO-8601 avec offset (ex:
		// "2026-07-10T05:25:45+00:00"), directement compatibles avec le mapping
		// ES `date` — pas de conversion de format nécessaire (contrairement à
		// l'ancien flux XML roulez-eco.fr).
		"mise_a_jour": miseAJour,
		"autoroute":   record["pop"] == "A",
	}
	for fuel, price := range prices {
		document[fuel] = price
	}
	return document, nil
}

// ParseRecords parse les enregistrements du flux instantané en documents prêts à indexer.
//
// Une station dont les attributs sont malformés est ignorée plutôt que de faire
// échouer l'ingestion des ~9800 autres stations du flux.
func ParseRecords(records []Record) []es.Document {
	documents := make([]es.Document, 0, len(records))
	for _, record := range records {
		document, err := parseRecord(record)
		if err != nil {
			slog.Warn("station_parse_skipped", "station_id", record["id"], "error", err.Error())
			continue
		}
		if document != nil {
			documents = append(documents, document)
		}
	}
	return documents
}

// maxStaleShare borne la part de l'index que RemoveStale accepte de supprimer
// en une fois : au-delà, le flux est plus probablement tronqué (incident côté
// source) que des centaines de stations fermées en dix minutes.
const maxStaleShare = 0.05

// RemoveStale supprime de `indexAlias` les stations absentes de `documents`,
// c'est-à-dire retirées du flux (fermeture définitive) : sans cela, leur
// dernier prix resterait affiché, et en tête d'un tri par prix s'il était bas.
func RemoveStale(ctx context.Context, client *elasticsearch.Client, indexAlias string, documents []es.Document) error {
	if len(documents) == 0 {
		return nil
	}
	ids := make([]string, len(documents))
	for i, doc := range documents {
		ids[i] = doc["_id"].(string)
	}
	query := map[string]any{"query": map[string]any{"bool": map[string]any{
		"must_not": []any{map[string]any{"ids": map[string]any{"values": ids}}},
	}}}
	payload, err := json.Marshal(query)
	if err != nil {
		return err
	}

	res, err := client.Count(client.Count.WithContext(ctx), client.Count.WithIndex(indexAlias),
		client.Count.WithBody(bytes.NewReader(payload)))
	if err != nil {
		return err
	}
	var counted struct {
		Count int `json:"count"`
	}
	err = json.NewDecoder(res.Body).Decode(&counted)
	res.Body.Close()
	if err != nil || res.IsError() {
		return fmt.Errorf("stations: comptage des stations retirées impossible (%s) : %v", res.Status(), err)
	}
	if counted.Count == 0 {
		return nil
	}
	if float64(counted.Count) > maxStaleShare*float64(len(documents)) {
		slog.Warn("stations_stale_removal_skipped", "stale", counted.Count, "feed", len(documents))
		return nil
	}

	res, err = client.DeleteByQuery([]string{indexAlias}, bytes.NewReader(payload),
		client.DeleteByQuery.WithContext(ctx), client.DeleteByQuery.WithConflicts("proceed"))
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.IsError() {
		return fmt.Errorf("stations: suppression des stations retirées : %s", res.Status())
	}
	slog.Info("stations_stale_removed", "count", counted.Count)
	return nil
}

// Ingest télécharge, parse et indexe les stations depuis `sourceURL`, puis
// ajoute les nouveaux relevés de prix à l'historique `historyStream` (vide :
// pas d'historique).
//
// Les compteurs et l'erreur retournés concernent l'index des stations, qui
// sert l'API. Un échec de l'historique est journalisé sans faire échouer
// l'ingestion : les relevés manqués seront rattrapés à la suivante tant que la
// station n'a pas republié de prix entre-temps.
func Ingest(
	ctx context.Context, client *elasticsearch.Client, indexAlias, historyStream, sourceURL string,
) (success, failed int, err error) {
	records, err := FetchRecords(ctx, sourceURL)
	if err != nil {
		return 0, 0, err
	}
	documents := ParseRecords(records)

	success, failed, err = es.BulkIndex(ctx, client, indexAlias, slices.Values(documents))
	if err != nil {
		return success, failed, err
	}
	slog.Info("stations_ingestion_completed", "success", success, "errors", failed)
	if failed == 0 {
		if err := RemoveStale(ctx, client, indexAlias, documents); err != nil {
			slog.Error("stations_stale_removal_failed", "error", err.Error())
		}
	}

	if historyStream != "" {
		created, known, historyFailed, historyErr := RecordHistory(ctx, client, historyStream, ParseHistory(records))
		if historyErr != nil {
			slog.Error("price_history_failed", "data_stream", historyStream, "error", historyErr.Error())
		} else {
			slog.Info("price_history_recorded",
				"data_stream", historyStream, "created", created, "known", known, "errors", historyFailed)
		}
	}
	return success, failed, nil
}
