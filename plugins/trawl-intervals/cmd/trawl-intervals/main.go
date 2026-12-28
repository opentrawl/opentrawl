package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit/control"
	"github.com/opentrawl/opentrawl/trawlkit/livearchive"
	"github.com/opentrawl/opentrawl/trawlkit/render"
)

type activityID string
type inclusiveUpperDay string
type completedScanDay string

func main() {
	os.Exit(livearchive.Serve(livearchive.Reader[activityID, inclusiveUpperDay, completedScanDay]{
		ID: "intervals", Name: "Intervals.icu", Singular: "activity", Plural: "activities",
		Coverage: "excludes Strava imports",
		Host:     "intervals.icu", Credential: livearchive.BasicAuth("API_KEY"),
		Privacy: control.Privacy{
			Reads:           "Your recorded activities and the athlete ID of the connected account.",
			LeavesMachine:   "The API key and requested date range go to Intervals.icu.",
			NetworkRequests: "HTTPS GET requests to intervals.icu during connection and sync.",
		},
		Identify: currentAthlete, Schema: activitySchema, ReadPage: readActivities, Detail: openActivity,
	}))
}

func currentAthlete(ctx context.Context, client livearchive.Client) (livearchive.AccountID, error) {
	response, err := client.Get(ctx, "/api/v1/athlete/0/profile", nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = response.Body.Close() }()
	var profile struct {
		Athlete struct {
			ID livearchive.AccountID `json:"id"`
		} `json:"athlete"`
	}
	if err = json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&profile); err != nil {
		return "", render.ExternalPluginOperationFailed("Could not read the athlete profile from Intervals.icu")
	}
	return profile.Athlete.ID, nil
}

const activitiesPerPage = 100

// The service filters on activity date, not modification date. Re-read a
// fortnight on refresh and revisit older edits once a month.
func oldestActivityDay(started time.Time, previous completedScanDay) (string, error) {
	if previous != "" {
		last, err := time.Parse(time.DateOnly, string(previous))
		if err != nil {
			return "", err
		}
		if started.Year() == last.Year() && started.Month() == last.Month() {
			return last.AddDate(0, 0, -14).Format(time.DateOnly), nil
		}
	}
	return time.Unix(0, 0).UTC().Format(time.DateOnly), nil
}

func readActivities(ctx context.Context, client livearchive.Client, scan livearchive.Position[inclusiveUpperDay, completedScanDay], changes *livearchive.Changes[activityID]) (livearchive.Next[inclusiveUpperDay, completedScanDay], error) {
	var incomplete livearchive.Next[inclusiveUpperDay, completedScanDay]
	day, err := oldestActivityDay(scan.Started, scan.LastCompleted)
	if err != nil {
		return incomplete, err
	}
	query := url.Values{
		"oldest": {day}, "limit": {strconv.Itoa(activitiesPerPage)},
		"fields": {"id,type,source,name,description,start_date,start_date_local,elapsed_time,moving_time,distance,total_elevation_gain"},
	}
	if scan.Resume != "" {
		query.Set("newest", string(scan.Resume))
	}
	res, err := client.Get(ctx, "/api/v1/athlete/0/activities", query)
	if err != nil {
		return incomplete, err
	}
	defer func() { _ = res.Body.Close() }()
	var rows []json.RawMessage
	// Bound each page even when a server ignores the requested record limit.
	decoder := json.NewDecoder(io.LimitReader(res.Body, 16<<20))
	if err = decoder.Decode(&rows); err != nil || rows == nil || len(rows) > activitiesPerPage {
		return incomplete, render.ExternalPluginOperationFailed("Expected one page of Intervals.icu activities")
	}
	if _, err = decoder.Token(); !errors.Is(err, io.EOF) {
		return incomplete, render.ExternalPluginOperationFailed("Unexpected content after activities")
	}
	var last inclusiveUpperDay
	for _, original := range rows {
		var a activity
		if err = json.Unmarshal(original, &a); err != nil {
			return incomplete, render.ExternalPluginOperationFailed("Could not decode an activity")
		}
		local, err := time.Parse("2006-01-02T15:04:05", a.WallClock)
		if err != nil {
			return incomplete, render.ExternalPluginOperationFailed("Missing or invalid activity local time")
		}
		last = inclusiveUpperDay(local.Format(time.DateOnly))
		// Strava-origin rows are placeholders. They still count for pagination.
		if a.Source == "STRAVA" {
			continue
		}
		if err = a.save(local, original, changes); err != nil {
			return incomplete, err
		}
	}
	if len(rows) < activitiesPerPage {
		return scan.Complete(completedScanDay(scan.Started.Format(time.DateOnly))), nil
	}
	// Start on the same local day again, so splitting a day never loses a ride.
	if scan.Resume != "" && last >= scan.Resume {
		return incomplete, render.ExternalPluginOperationFailed("Cannot safely page beyond this activity day")
	}
	return scan.More(last), nil
}
