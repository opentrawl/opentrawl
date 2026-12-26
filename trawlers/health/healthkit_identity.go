package health

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	contract "github.com/opentrawl/opentrawl/trawlers/health/proto/trawl/health"
	"google.golang.org/protobuf/proto"
)

// A HealthKit deletion is final. A current change can overtake a historical
// page, including when neither the sample nor its derived record exists yet.
func healthUUIDDeleted(ctx context.Context, runner sqlQueryRunner, uuid string) (bool, error) {
	var deleted bool
	err := runner.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM health_deleted_uuids WHERE sample_uuid=?)", strings.TrimSpace(uuid)).Scan(&deleted)
	return deleted, err
}

func (stats *healthImportStatistics) deleteHealthKitObject(ctx context.Context, tx *sql.Tx, uuid string) error {
	if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO health_deleted_uuids VALUES(?)", uuid); err != nil {
		return err
	}
	samples, err := tx.ExecContext(ctx, "DELETE FROM health_samples WHERE sample_uuid!='' AND sample_uuid=?", uuid)
	if err != nil {
		return err
	}
	removed, err := samples.RowsAffected()
	if err != nil {
		return err
	}
	stats.recordsRemoved += uint64(removed)

	records, err := tx.ExecContext(ctx, "DELETE FROM health_records WHERE reference IN (?,?,?,?,?)",
		healthRecordReference(healthRecordKindSleepSession, uuid), healthRecordReference(healthRecordKindECG, uuid),
		healthRecordReference(healthRecordKindAudiogram, uuid), healthRecordReference(healthRecordKindCorrelation, uuid),
		healthRecordReference(healthRecordKindClinical, uuid))
	if err != nil {
		return err
	}
	removed, err = records.RowsAffected()
	if err != nil {
		return err
	}
	stats.recordsRemoved += uint64(removed)

	var ref string
	err = tx.QueryRowContext(ctx, "DELETE FROM health_workout_aliases WHERE alias_key=? RETURNING workout_reference", workoutSourceKindHealthKitBatch+":"+uuid).Scan(&ref)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return stats.rebuildWorkout(ctx, tx, ref)
}

// A workout can still have other contributors, such as a HealthFit file.
// Rebuild its presentation without carrying over fields from the deleted source.
func (stats *healthImportStatistics) rebuildWorkout(ctx context.Context, tx *sql.Tx, ref string) error {
	rows, err := tx.QueryContext(ctx, "SELECT source_workout FROM health_workout_aliases WHERE workout_reference=? ORDER BY rowid", ref)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var merged *contract.HealthWorkout
	for rows.Next() {
		var encoded []byte
		if err := rows.Scan(&encoded); err != nil {
			return err
		}
		source := &contract.HealthWorkout{}
		if err := proto.Unmarshal(encoded, source); err != nil {
			return err
		}
		if merged == nil {
			merged = source
		} else {
			merged = mergeWorkoutRecords(merged, source)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if merged == nil {
		_, err := tx.ExecContext(ctx, "DELETE FROM health_records WHERE reference=?", ref)
		stats.recordsRemoved++
		return err
	}
	start := merged.GetStartTime().GetSeconds()
	offset := workoutUTCOffset(merged)
	_, _, err = upsertStoredHealthRecord(ctx, tx, ref, healthRecordKindWorkout, start, merged.GetEndTime().GetSeconds(), offset,
		localCalendarDateForUnixAndOffset(start, offset), merged, merged.GetDevice(), "", summarizeWorkoutProvenance(merged.GetContributingSources()))
	stats.workoutsUpdated++
	return err
}

func storeHealthSleepSession(ctx context.Context, runner sqlQueryRunner, session *contract.HealthSleepSession, deviceName, exportedAt, origin string) (bool, error) {
	uuid := strings.TrimSpace(session.GetHealthkitSampleUuid())
	xmlID := healthSleepSessionCanonicalID(session)
	ref := healthRecordReference(healthRecordKindSleepSession, xmlID)
	if uuid != "" {
		deleted, err := healthUUIDDeleted(ctx, runner, uuid)
		if err != nil || deleted {
			return false, err
		}
		if _, err := runner.ExecContext(ctx, "DELETE FROM health_records WHERE reference=?", ref); err != nil {
			return false, err
		}
		ref = healthRecordReference(healthRecordKindSleepSession, uuid)
	} else {
		stages, err := readStoredHealthRecords(ctx, runner, "WHERE record_kind='sleep' AND start_unix=?", session.GetStartTime().GetSeconds())
		if err != nil {
			return false, err
		}
		for _, stored := range stages {
			if healthSleepSessionCanonicalID(stored.record.(*contract.HealthSleepSession)) == xmlID {
				return false, nil
			}
		}
	}
	end := session.GetEndTime().GetSeconds()
	offset := session.GetUtcOffsetSeconds()
	added, _, err := upsertStoredHealthRecord(ctx, runner, ref, healthRecordKindSleepSession,
		session.GetStartTime().GetSeconds(), end, offset, localCalendarDateForUnixAndOffset(end, offset),
		session, deviceName, exportedAt, origin)
	return added, err
}
