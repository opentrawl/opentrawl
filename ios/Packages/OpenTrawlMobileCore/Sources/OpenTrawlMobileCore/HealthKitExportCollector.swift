import CryptoKit
import Foundation
import OSLog
import SwiftProtobuf
import TrawlClient

#if canImport(HealthKit)
import HealthKit

/// Progress update emitted while reading Apple Health deltas into the durable
/// protobuf outbox.
public struct HealthKitCollectionProgress: Sendable, Equatable {
    public let phaseDescription: String
    public let completedTypeCount: Int
    public let totalTypeCount: Int
    public let readRecordCount: Int
    public let spooledBatchCount: Int

    public var completionFraction: Double {
        guard totalTypeCount > 0 else { return 0 }
        return min(1.0, Double(completedTypeCount) / Double(totalTypeCount))
    }

    public init(
        phaseDescription: String,
        completedTypeCount: Int,
        totalTypeCount: Int,
        readRecordCount: Int,
        spooledBatchCount: Int
    ) {
        self.phaseDescription = phaseDescription
        self.completedTypeCount = completedTypeCount
        self.totalTypeCount = totalTypeCount
        self.readRecordCount = readRecordCount
        self.spooledBatchCount = spooledBatchCount
    }
}

/// Result of one Apple Health collection pass into the durable outbox.
public struct HealthKitCollectionPassResult: Sendable, Equatable {
    public var spooledBatchCount: Int = 0
    public var readSampleCount: Int = 0
    public var readWorkoutCount: Int = 0
    public var readSleepSessionCount: Int = 0
    public var readElectrocardiogramCount: Int = 0
    public var readActivitySummaryCount: Int = 0
    public var readDailyMetricDayCount: Int = 0
    public var deletedSampleCount: Int = 0
    public var waitingForDeviceUnlock: Bool = false
    public var moreHistoryRemaining: Bool = false
}

/// Reads Apple Health directly into `Trawl_Health_HealthKitExportBatch` binary
/// protobufs spooled into `DurableHealthIngestOutbox`.
///
/// Key design choices informed by real device runs:
/// 1. Priority Tier 1 (source-priority deduplicated daily metrics via
///    `HKStatisticsCollectionQuery`, Activity Rings, Workouts, Sleep, ECGs,
///    and core vitals) runs FIRST so high-signal history lands cleanly without
///    iPhone + Apple Watch double counting.
/// 2. Snapshot feeds (daily metrics & Activity Rings) are SHA-256 hash-gated so
///    unchanged foreground/hourly wakeups emit zero redundant batches.
/// 3. Collection spools locally first (never blocking HealthKit reads on
///    network timeouts) with both a record count cap and a serialized byte cap
///    safely under the server's 16 MiB limit.
/// 4. Every quantity sample is converted via canonical `HKUnit`s (or
///    `preferredUnits(for:)`) rather than parsing `.description`.
/// 5. Anchors commit ONLY after the batch is durably spooled to disk.
public struct HealthKitExportCollector: Sendable {
    public let healthStore: HKHealthStore
    public let deviceName: String

    private static let logger = Logger(subsystem: "org.opentrawl.ios", category: "health-export")
    private static let anchoredQueryPageSize = 20_000
    private static let maximumRecordsPerUploadedBatch = 4_000
    private static let maximumEstimatedBytesPerUploadedBatch = 3_500_000

    public init(healthStore: HKHealthStore, deviceName: String) {
        self.healthStore = healthStore
        self.deviceName = deviceName
    }

    // MARK: Priority-ordered HealthKit type catalogue

    // Tier 1: high-signal, low-volume vitals and body metrics that complete in
    // seconds right after deduplicated daily metrics, workouts, sleep, and ECGs.
    private static let priorityQuantityIdentifiers = [
        "RestingHeartRate",
        "HeartRateVariabilitySDNN",
        "VO2Max",
        "WalkingHeartRateAverage",
        "BodyMass",
        "BodyFatPercentage",
        "LeanBodyMass",
        "OxygenSaturation",
        "RespiratoryRate",
        "AppleSleepingWristTemperature",
        "AppleSleepingBreathingDisturbances",
        "BloodPressureSystolic",
        "BloodPressureDiastolic",
        "HeartRateRecoveryOneMinute",
        "BloodGlucose",
    ]

    // Tier 2: high-volume raw sensor series (e.g. 5-second ActiveEnergyBurned,
    // StepCount, HeartRate) streamed in bounded chunks after Tier 1 is already
    // live on the archive Mac.
    private static let secondaryQuantityIdentifiers = [
        "StepCount",
        "ActiveEnergyBurned",
        "AppleExerciseTime",
        "AppleMoveTime",
        "AppleStandTime",
        "DistanceWalkingRunning",
        "DistanceCycling",
        "DistanceSwimming",
        "FlightsClimbed",
        "HeartRate",
        "BasalEnergyBurned",
        "BodyMassIndex",
        "Height",
        "WaistCircumference",
        "ElectrodermalActivity",
        "CrossCountrySkiingSpeed",
        "CyclingCadence",
        "CyclingFunctionalThresholdPower",
        "CyclingPower",
        "CyclingSpeed",
        "DistanceCrossCountrySkiing",
        "DistanceDownhillSnowSports",
        "DistancePaddleSports",
        "DistanceRowing",
        "DistanceSkatingSports",
        "DistanceWheelchair",
        "EstimatedWorkoutEffortScore",
        "PaddleSportsSpeed",
        "PhysicalEffort",
        "PushCount",
        "RowingSpeed",
        "RunningPower",
        "RunningSpeed",
        "SwimmingStrokeCount",
        "UnderwaterDepth",
        "WorkoutEffortScore",
        "EnvironmentalAudioExposure",
        "EnvironmentalSoundReduction",
        "HeadphoneAudioExposure",
        "AtrialFibrillationBurden",
        "HeartRateVariabilityRMSSD",
        "PeripheralPerfusionIndex",
        "AppleWalkingSteadiness",
        "RunningGroundContactTime",
        "RunningStrideLength",
        "RunningVerticalOscillation",
        "SixMinuteWalkTestDistance",
        "StairAscentSpeed",
        "StairDescentSpeed",
        "WalkingAsymmetryPercentage",
        "WalkingDoubleSupportPercentage",
        "WalkingSpeed",
        "WalkingStepLength",
        "DietaryBiotin",
        "DietaryCaffeine",
        "DietaryCalcium",
        "DietaryCarbohydrates",
        "DietaryChloride",
        "DietaryCholesterol",
        "DietaryChromium",
        "DietaryCopper",
        "DietaryEnergyConsumed",
        "DietaryFatMonounsaturated",
        "DietaryFatPolyunsaturated",
        "DietaryFatSaturated",
        "DietaryFatTotal",
        "DietaryFiber",
        "DietaryFolate",
        "DietaryIodine",
        "DietaryIron",
        "DietaryMagnesium",
        "DietaryManganese",
        "DietaryMolybdenum",
        "DietaryNiacin",
        "DietaryPantothenicAcid",
        "DietaryPhosphorus",
        "DietaryPotassium",
        "DietaryProtein",
        "DietaryRiboflavin",
        "DietarySelenium",
        "DietarySodium",
        "DietarySugar",
        "DietaryThiamin",
        "DietaryVitaminA",
        "DietaryVitaminB12",
        "DietaryVitaminB6",
        "DietaryVitaminC",
        "DietaryVitaminD",
        "DietaryVitaminE",
        "DietaryVitaminK",
        "DietaryWater",
        "DietaryZinc",
        "BloodAlcoholContent",
        "InsulinDelivery",
        "NumberOfAlcoholicBeverages",
        "NumberOfTimesFallen",
        "TimeInDaylight",
        "UVExposure",
        "WaterTemperature",
        "BasalBodyTemperature",
        "ForcedExpiratoryVolume1",
        "ForcedVitalCapacity",
        "InhalerUsage",
        "PeakExpiratoryFlowRate",
        "BodyTemperature",
    ]

    private static let priorityCategoryIdentifiers = [
        "SleepAnalysis",
        "MindfulSession",
        "AppleStandHour",
        "HighHeartRateEvent",
        "LowHeartRateEvent",
        "IrregularHeartRhythmEvent",
        "LowCardioFitnessEvent",
        "HypertensionEvent",
        "SleepApneaEvent",
    ]

    private static let secondaryCategoryIdentifiers = [
        "EnvironmentalAudioExposureEvent",
        "HeadphoneAudioExposureEvent",
        "AppleWalkingSteadinessEvent",
        "HandwashingEvent",
        "ToothbrushingEvent",
        "BleedingAfterMenopause",
        "BleedingAfterPregnancy",
        "BleedingDuringPregnancy",
        "CervicalMucusQuality",
        "Contraceptive",
        "InfrequentMenstrualCycles",
        "IntermenstrualBleeding",
        "IrregularMenstrualCycles",
        "Lactation",
        "MenopausalState",
        "MenstrualFlow",
        "OvulationTestResult",
        "PersistentIntermenstrualBleeding",
        "Pregnancy",
        "PregnancyTestResult",
        "ProgesteroneTestResult",
        "ProlongedMenstrualPeriods",
        "SexualActivity",
        "AbdominalCramps",
        "Acne",
        "AppetiteChanges",
        "BladderIncontinence",
        "Bloating",
        "BreastPain",
        "ChestTightnessOrPain",
        "Chills",
        "Constipation",
        "Coughing",
        "Diarrhea",
        "Dizziness",
        "DrySkin",
        "Fainting",
        "Fatigue",
        "Fever",
        "GeneralizedBodyAche",
        "HairLoss",
        "Headache",
        "Heartburn",
        "HotFlashes",
        "LossOfSmell",
        "LossOfTaste",
        "LowerBackPain",
        "MemoryLapse",
        "MoodChanges",
        "Nausea",
        "NightSweats",
        "PelvicPain",
        "RapidPoundingOrFlutteringHeartbeat",
        "RunnyNose",
        "ShortnessOfBreath",
        "SinusCongestion",
        "SkippedHeartbeat",
        "SleepChanges",
        "SoreThroat",
        "VaginalDryness",
        "Vomiting",
        "Wheezing",
    ]

    /// Priority-ordered sample types: Workouts, Sleep, ECGs, and core vitals
    /// run FIRST before high-volume secondary series such as HeartRate.
    public static var priorityOrderedSampleTypes: [HKSampleType] {
        var types: [HKSampleType] = [
            HKObjectType.workoutType(),
            HKObjectType.electrocardiogramType(),
        ]
        types += priorityCategoryIdentifiers.compactMap {
            HKObjectType.categoryType(forIdentifier: HKCategoryTypeIdentifier(rawValue: "HKCategoryTypeIdentifier" + $0))
        }
        types += priorityQuantityIdentifiers.compactMap {
            HKObjectType.quantityType(forIdentifier: HKQuantityTypeIdentifier(rawValue: "HKQuantityTypeIdentifier" + $0))
        }
        types += secondaryQuantityIdentifiers.compactMap {
            HKObjectType.quantityType(forIdentifier: HKQuantityTypeIdentifier(rawValue: "HKQuantityTypeIdentifier" + $0))
        }
        types += secondaryCategoryIdentifiers.compactMap {
            HKObjectType.categoryType(forIdentifier: HKCategoryTypeIdentifier(rawValue: "HKCategoryTypeIdentifier" + $0))
        }
        return types
    }

    public static var allRequestedReadObjectTypes: Set<HKObjectType> {
        var readSet = Set<HKObjectType>(priorityOrderedSampleTypes)
        readSet.insert(HKObjectType.activitySummaryType())
        return readSet
    }

    public static var backgroundObservedSampleTypes: [HKSampleType] {
        [
            HKObjectType.workoutType(),
            HKCategoryType(.sleepAnalysis),
            HKQuantityType(.stepCount),
            HKQuantityType(.heartRate),
            HKQuantityType(.restingHeartRate),
            HKQuantityType(.heartRateVariabilitySDNN),
            HKQuantityType(.bodyMass),
            HKCategoryType(.mindfulSession),
        ]
    }

    // MARK: Anchored delta collection (spool-only while unlocked)

    public func collectDeltasIntoOutbox(
        anchorStore: HealthKitAnchorStore,
        outbox: DurableHealthIngestOutbox,
        diagnosticLog: MobileSyncDiagnosticLog? = nil,
        timeBudget: Duration? = nil,
        reconcileFullDailyHistory: Bool = false,
        onDrainCheckpoint: (@Sendable () async -> Void)? = nil,
        onProgress: (@Sendable (HealthKitCollectionProgress) async -> Void)? = nil
    ) async throws -> HealthKitCollectionPassResult {
        let clock = ContinuousClock()
        let started = clock.now
        let orderedTypes = Self.priorityOrderedSampleTypes
        let tier1Count = 2 + Self.priorityCategoryIdentifiers.count + Self.priorityQuantityIdentifiers.count
        var result = HealthKitCollectionPassResult()
        var batchesSinceLastCheckpoint = 0

        await diagnosticLog?.record(category: "health", message: "collection pass started (types=\(orderedTypes.count), tier1=\(tier1Count))")

        // Step 1: Collect source-priority deduplicated daily metrics via
        // HKStatisticsCollectionQuery. Run the 10-year query once (or during
        // explicit/weekly full reconciliation) so normal foreground opens only
        // scan the recent 14 days (~0.2 s instead of 15-20 s) and preserve
        // budget for anchored historical sample collection.
        let existingFullDigest = await anchorStore.readSnapshotDigest(named: "daily-metrics-full")
        let fullDigestDate = await anchorStore.snapshotDigestModificationDate(named: "daily-metrics-full")
        let fullReconciliationIntervalSeconds: TimeInterval = 7 * 24 * 60 * 60
        let fullDigestStale = fullDigestDate.map { Date().timeIntervalSince($0) >= fullReconciliationIntervalSeconds } ?? true
        let shouldQueryFullDailyHistory =
            existingFullDigest == nil
            || reconcileFullDailyHistory
            || (timeBudget == nil && fullDigestStale)
        let dailyMetricsDaysBack = shouldQueryFullDailyHistory ? 3650 : 14
        let dailyMetricsDigestKey = shouldQueryFullDailyHistory ? "daily-metrics-full" : "daily-metrics-recent"
        do {
            let dailyMetrics = try await fetchDeduplicatedDailyMetrics(daysBack: dailyMetricsDaysBack)
            if !dailyMetrics.isEmpty {
                var digestBatch = Trawl_Health_HealthKitExportBatch()
                digestBatch.dailyMetrics = dailyMetrics
                let digest = Self.sha256Hex(try digestBatch.serializedData())
                let previousDigest = await anchorStore.readSnapshotDigest(named: dailyMetricsDigestKey)
                if digest != previousDigest {
                    var metricsBatch = newEmptyBatch()
                    metricsBatch.dailyMetrics = dailyMetrics
                    try await outbox.enqueue(metricsBatch)
                    try await anchorStore.saveSnapshotDigest(digest, named: dailyMetricsDigestKey)
                    result.spooledBatchCount += 1
                    result.readDailyMetricDayCount += dailyMetrics.count
                    batchesSinceLastCheckpoint += 1
                    await diagnosticLog?.record(category: "health", message: "spooled \(dailyMetricsDigestKey) days=\(dailyMetrics.count)")
                }
            }
        } catch let error as HKError where error.code == .errorDatabaseInaccessible {
            result.waitingForDeviceUnlock = true
            result.moreHistoryRemaining = true
            await diagnosticLog?.record(category: "health", message: "paused during daily-metrics: device locked")
            return result
        } catch {
            Self.logger.notice("daily statistics read skipped: \(error.localizedDescription, privacy: .public)")
            await diagnosticLog?.record(category: "health", message: "daily-metrics skipped: \(error.localizedDescription)")
        }

        // Step 2: Collect recent Activity Summaries (last 90 days), hash-gated so
        // unchanged rings emit 0 batches on foreground and hourly wakeups.
        do {
            let summaries = try await fetchRecentActivitySummaries(daysBack: 90)
            if !summaries.isEmpty {
                var digestBatch = Trawl_Health_HealthKitExportBatch()
                digestBatch.activitySummaries = summaries
                let digest = Self.sha256Hex(try digestBatch.serializedData())
                let previousDigest = await anchorStore.readSnapshotDigest(named: "activity-summaries-90d")
                if digest != previousDigest {
                    var summaryBatch = newEmptyBatch()
                    summaryBatch.activitySummaries = summaries
                    try await outbox.enqueue(summaryBatch)
                    try await anchorStore.saveSnapshotDigest(digest, named: "activity-summaries-90d")
                    result.spooledBatchCount += 1
                    result.readActivitySummaryCount += summaries.count
                    batchesSinceLastCheckpoint += 1
                    await diagnosticLog?.record(category: "health", message: "spooled activity-summaries-90d count=\(summaries.count)")
                }
            }
        } catch let error as HKError where error.code == .errorDatabaseInaccessible {
            result.waitingForDeviceUnlock = true
            result.moreHistoryRemaining = true
            await diagnosticLog?.record(category: "health", message: "paused during activity-summaries: device locked")
            return result
        } catch {
            Self.logger.notice("activity summary read skipped: \(error.localizedDescription, privacy: .public)")
            await diagnosticLog?.record(category: "health", message: "activity-summaries skipped: \(error.localizedDescription)")
        }

        // Step 3: Walk every HealthKit type in priority order, spooling locally
        // while unlocked and checkpoint-draining after Tier 1 and every 12 batches
        // during Tier 2 so high-signal data lands within seconds and disk stays bounded.
        outer: for (index, sampleType) in orderedTypes.enumerated() {
            if index == tier1Count, batchesSinceLastCheckpoint > 0, let onDrainCheckpoint {
                await diagnosticLog?.record(category: "health", message: "tier1 complete; draining \(batchesSinceLastCheckpoint) spooled batches")
                await onDrainCheckpoint()
                batchesSinceLastCheckpoint = 0
            }

            let displayLabel = Self.humanLabel(for: sampleType.identifier)
            var currentAnchor = await anchorStore.readAnchorData(forTypeIdentifier: sampleType.identifier).flatMap {
                try? NSKeyedUnarchiver.unarchivedObject(ofClass: HKQueryAnchor.self, from: $0)
            }
            let canonicalUnit: HKUnit?
            do {
                canonicalUnit = try await resolveUnit(for: sampleType)
            } catch let error as HKError where error.code == .errorDatabaseInaccessible {
                result.waitingForDeviceUnlock = true
                result.moreHistoryRemaining = true
                await diagnosticLog?.record(category: "health", message: "paused on \(sampleType.identifier) unit lookup: device locked")
                break outer
            } catch {
                await diagnosticLog?.record(category: "health", message: "unit lookup skipped for \(sampleType.identifier): \(error.localizedDescription)")
                canonicalUnit = nil
            }

            while true {
                if let timeBudget, clock.now - started > timeBudget {
                    result.moreHistoryRemaining = true
                    await diagnosticLog?.record(category: "health", message: "time budget reached at \(sampleType.identifier)")
                    break outer
                }
                try Task.checkCancellation()

                let page: HKAnchoredObjectQueryDescriptor<HKSample>.Result
                do {
                    page = try await HKAnchoredObjectQueryDescriptor(
                        predicates: [.sample(type: sampleType)],
                        anchor: currentAnchor,
                        limit: Self.anchoredQueryPageSize
                    ).result(for: healthStore)
                } catch let error as HKError where error.code == .errorDatabaseInaccessible {
                    result.waitingForDeviceUnlock = true
                    result.moreHistoryRemaining = true
                    await diagnosticLog?.record(category: "health", message: "paused on \(sampleType.identifier): device locked")
                    break outer
                } catch let error as HKError {
                    await diagnosticLog?.record(category: "health", message: "skipped \(sampleType.identifier): HKError(\(error.code.rawValue)) \(error.localizedDescription)")
                    break
                } catch {
                    await diagnosticLog?.record(category: "health", message: "skipped \(sampleType.identifier): \(error.localizedDescription)")
                    break
                }

                let addedCount = page.addedSamples.count
                let deletedCount = page.deletedObjects.count

                if addedCount > 0 || deletedCount > 0 {
                    let batches = buildBatches(
                        from: page.addedSamples,
                        canonicalUnit: canonicalUnit,
                        deletedUUIDs: page.deletedObjects.map(\.uuid.uuidString)
                    )
                    for batch in batches {
                        try await outbox.enqueue(batch)
                        result.spooledBatchCount += 1
                        batchesSinceLastCheckpoint += 1
                        result.readSampleCount += batch.samples.count
                        result.readWorkoutCount += batch.workouts.count
                        result.readSleepSessionCount += batch.sleepSessions.count
                        result.readElectrocardiogramCount += batch.electrocardiograms.count
                        result.deletedSampleCount += batch.deletedHealthkitSampleUuids.count
                    }
                }

                let encodedAnchor = try NSKeyedArchiver.archivedData(
                    withRootObject: page.newAnchor,
                    requiringSecureCoding: true
                )
                try await anchorStore.saveAnchorData(encodedAnchor, forTypeIdentifier: sampleType.identifier)
                currentAnchor = page.newAnchor

                let totalRead = result.readSampleCount + result.readWorkoutCount + result.readSleepSessionCount + result.readElectrocardiogramCount
                if let onProgress {
                    await onProgress(HealthKitCollectionProgress(
                        phaseDescription: "Reading \(displayLabel)",
                        completedTypeCount: index + 1,
                        totalTypeCount: orderedTypes.count,
                        readRecordCount: totalRead,
                        spooledBatchCount: result.spooledBatchCount
                    ))
                }

                if index >= tier1Count, batchesSinceLastCheckpoint >= 12, let onDrainCheckpoint {
                    await onDrainCheckpoint()
                    batchesSinceLastCheckpoint = 0
                }

                if addedCount + deletedCount < Self.anchoredQueryPageSize {
                    break
                }
            }
        }

        await diagnosticLog?.record(
            category: "health",
            message: "collection pass finished spooled=\(result.spooledBatchCount) samples=\(result.readSampleCount) workouts=\(result.readWorkoutCount) sleep=\(result.readSleepSessionCount) locked=\(result.waitingForDeviceUnlock) more=\(result.moreHistoryRemaining)"
        )
        return result
    }

    // MARK: Source-priority deduplicated daily statistics

    private func fetchDeduplicatedDailyMetrics(daysBack: Int) async throws -> [Trawl_Health_HealthDailyMetrics] {
        let calendar = Calendar.current
        let todayStart = calendar.startOfDay(for: Date())
        guard let startDate = calendar.date(byAdding: .day, value: -daysBack, to: todayStart) else {
            return []
        }
        let endDate = Date()
        var byDate: [String: Trawl_Health_HealthDailyMetrics] = [:]

        func ensureDay(_ date: Date) -> String {
            let key = Self.localCalendarDateString(date, timeZone: calendar.timeZone)
            if byDate[key] == nil {
                var entry = Trawl_Health_HealthDailyMetrics()
                entry.calendarDate = key
                byDate[key] = entry
            }
            return key
        }

        for (date, value) in try await fetchDailyStatistics(
            quantityType: HKQuantityType(.stepCount),
            options: .cumulativeSum,
            unit: .count(),
            startDate: startDate,
            endDate: endDate,
            anchorDate: todayStart
        ) {
            byDate[ensureDay(date)]?.stepCount = Int64(value.rounded())
        }

        for (date, value) in try await fetchDailyStatistics(
            quantityType: HKQuantityType(.activeEnergyBurned),
            options: .cumulativeSum,
            unit: .kilocalorie(),
            startDate: startDate,
            endDate: endDate,
            anchorDate: todayStart
        ) {
            byDate[ensureDay(date)]?.activeEnergyBurnedKilocalories = value
        }

        for (date, value) in try await fetchDailyStatistics(
            quantityType: HKQuantityType(.appleExerciseTime),
            options: .cumulativeSum,
            unit: .minute(),
            startDate: startDate,
            endDate: endDate,
            anchorDate: todayStart
        ) {
            byDate[ensureDay(date)]?.exerciseMinutes = value
        }

        for (date, value) in try await fetchDailyStatistics(
            quantityType: HKQuantityType(.distanceWalkingRunning),
            options: .cumulativeSum,
            unit: .meter(),
            startDate: startDate,
            endDate: endDate,
            anchorDate: todayStart
        ) {
            byDate[ensureDay(date)]?.walkingRunningDistanceMeters = value
        }

        for (date, value) in try await fetchDailyStatistics(
            quantityType: HKQuantityType(.flightsClimbed),
            options: .cumulativeSum,
            unit: .count(),
            startDate: startDate,
            endDate: endDate,
            anchorDate: todayStart
        ) {
            byDate[ensureDay(date)]?.flightsClimbed = Int64(value.rounded())
        }

        for (date, value) in try await fetchDailyStatistics(
            quantityType: HKQuantityType(.restingHeartRate),
            options: .discreteAverage,
            unit: .count().unitDivided(by: .minute()),
            startDate: startDate,
            endDate: endDate,
            anchorDate: todayStart
        ) {
            byDate[ensureDay(date)]?.restingHeartRateBeatsPerMinute = value
        }

        for (date, value) in try await fetchDailyStatistics(
            quantityType: HKQuantityType(.heartRateVariabilitySDNN),
            options: .discreteAverage,
            unit: .secondUnit(with: .milli),
            startDate: startDate,
            endDate: endDate,
            anchorDate: todayStart
        ) {
            byDate[ensureDay(date)]?.heartRateVariabilitySdnnMilliseconds = value
        }

        return byDate.keys.sorted().compactMap { byDate[$0] }
    }

    private func fetchDailyStatistics(
        quantityType: HKQuantityType,
        options: HKStatisticsOptions,
        unit: HKUnit,
        startDate: Date,
        endDate: Date,
        anchorDate: Date
    ) async throws -> [(Date, Double)] {
        let predicate = HKSamplePredicate.quantitySample(
            type: quantityType,
            predicate: HKQuery.predicateForSamples(withStart: startDate, end: endDate, options: .strictStartDate)
        )
        let descriptor = HKStatisticsCollectionQueryDescriptor(
            predicate: predicate,
            options: options,
            anchorDate: anchorDate,
            intervalComponents: DateComponents(day: 1)
        )
        let collection: HKStatisticsCollection
        do {
            collection = try await descriptor.result(for: healthStore)
        } catch let error as HKError where [
            .errorNoData,
            .errorAuthorizationDenied,
            .errorAuthorizationNotDetermined,
        ].contains(error.code) {
            return []
        }
        var results: [(Date, Double)] = []
        collection.enumerateStatistics(from: startDate, to: endDate) { statistics, _ in
            let quantity = options.contains(.cumulativeSum) ? statistics.sumQuantity() : statistics.averageQuantity()
            if let value = quantity?.doubleValue(for: unit), value.isFinite {
                results.append((statistics.startDate, value))
            }
        }
        return results
    }

    // MARK: Protobuf conversion & byte-capped batching

    private func newEmptyBatch() -> Trawl_Health_HealthKitExportBatch {
        var batch = Trawl_Health_HealthKitExportBatch()
        batch.exportedAt = Google_Protobuf_Timestamp(date: Date())
        batch.deviceName = deviceName
        return batch
    }

    private func buildBatches(
        from samples: [HKSample],
        canonicalUnit: HKUnit?,
        deletedUUIDs: [String]
    ) -> [Trawl_Health_HealthKitExportBatch] {
        var result: [Trawl_Health_HealthKitExportBatch] = []
        var current = newEmptyBatch()
        var currentCount = 0
        var estimatedBytes = 128

        func flushIfNeeded(force: Bool = false) {
            let overCount = currentCount >= Self.maximumRecordsPerUploadedBatch
            let overBytes = estimatedBytes >= Self.maximumEstimatedBytesPerUploadedBatch
            if force {
                if currentCount > 0 || !current.deletedHealthkitSampleUuids.isEmpty {
                    result.append(current)
                    current = newEmptyBatch()
                    currentCount = 0
                    estimatedBytes = 128
                }
            } else if overCount || overBytes {
                result.append(current)
                current = newEmptyBatch()
                currentCount = 0
                estimatedBytes = 128
            }
        }

        for sample in samples {
            switch sample {
            case let workout as HKWorkout:
                let converted = Self.convertWorkout(workout)
                current.workouts.append(converted)
                currentCount += 1
                estimatedBytes += 512 + Self.estimatedMetadataBytes(converted.metadataEntries)
            case let ecg as HKElectrocardiogram:
                let converted = Self.convertElectrocardiogram(ecg)
                current.electrocardiograms.append(converted)
                currentCount += 1
                estimatedBytes += 384 + Self.estimatedMetadataBytes(converted.metadataEntries)
            case let category as HKCategorySample
                where category.categoryType.identifier == HKCategoryTypeIdentifier.sleepAnalysis.rawValue:
                current.sleepSessions.append(Self.convertSleepSession(category))
                currentCount += 1
                estimatedBytes += 192
            default:
                if let converted = Self.convertGenericSample(sample, canonicalUnit: canonicalUnit) {
                    current.samples.append(converted)
                    currentCount += 1
                    estimatedBytes += 256 + Self.estimatedMetadataBytes(converted.metadataEntries)
                }
            }
            flushIfNeeded()
        }

        for deletedUUID in deletedUUIDs {
            current.deletedHealthkitSampleUuids.append(deletedUUID)
            estimatedBytes += 48
            if estimatedBytes >= Self.maximumEstimatedBytesPerUploadedBatch {
                flushIfNeeded(force: true)
            }
        }
        flushIfNeeded(force: true)
        return result
    }

    private static func estimatedMetadataBytes(_ entries: [Trawl_Health_HealthMetadataEntry]) -> Int {
        entries.reduce(0) { $0 + $1.key.utf8.count + $1.value.utf8.count + 8 }
    }

    private func resolveUnit(for sampleType: HKSampleType) async throws -> HKUnit? {
        guard let quantityType = sampleType as? HKQuantityType else { return nil }
        if let fixed = Self.canonicalUnit(for: quantityType.identifier) {
            return fixed
        }
        let units = try await healthStore.preferredUnits(for: [quantityType])
        return units[quantityType]
    }

    private static func canonicalUnit(for identifier: String) -> HKUnit? {
        switch identifier {
        case HKQuantityTypeIdentifier.stepCount.rawValue,
             HKQuantityTypeIdentifier.flightsClimbed.rawValue,
             HKQuantityTypeIdentifier.pushCount.rawValue,
             HKQuantityTypeIdentifier.swimmingStrokeCount.rawValue,
             HKQuantityTypeIdentifier.numberOfTimesFallen.rawValue,
             HKQuantityTypeIdentifier.numberOfAlcoholicBeverages.rawValue,
             HKQuantityTypeIdentifier.inhalerUsage.rawValue:
            return .count()
        case HKQuantityTypeIdentifier.distanceWalkingRunning.rawValue,
             HKQuantityTypeIdentifier.distanceCycling.rawValue,
             HKQuantityTypeIdentifier.distanceSwimming.rawValue,
             HKQuantityTypeIdentifier.distanceCrossCountrySkiing.rawValue,
             HKQuantityTypeIdentifier.distanceDownhillSnowSports.rawValue,
             HKQuantityTypeIdentifier.distancePaddleSports.rawValue,
             HKQuantityTypeIdentifier.distanceRowing.rawValue,
             HKQuantityTypeIdentifier.distanceSkatingSports.rawValue,
             HKQuantityTypeIdentifier.distanceWheelchair.rawValue,
             HKQuantityTypeIdentifier.sixMinuteWalkTestDistance.rawValue,
             HKQuantityTypeIdentifier.height.rawValue,
             HKQuantityTypeIdentifier.waistCircumference.rawValue,
             HKQuantityTypeIdentifier.runningStrideLength.rawValue,
             HKQuantityTypeIdentifier.walkingStepLength.rawValue,
             HKQuantityTypeIdentifier.underwaterDepth.rawValue:
            return .meter()
        case HKQuantityTypeIdentifier.runningVerticalOscillation.rawValue:
            return .meterUnit(with: .centi)
        case HKQuantityTypeIdentifier.activeEnergyBurned.rawValue,
             HKQuantityTypeIdentifier.basalEnergyBurned.rawValue,
             HKQuantityTypeIdentifier.dietaryEnergyConsumed.rawValue:
            return .kilocalorie()
        case HKQuantityTypeIdentifier.appleExerciseTime.rawValue,
             HKQuantityTypeIdentifier.appleMoveTime.rawValue,
             HKQuantityTypeIdentifier.appleStandTime.rawValue,
             HKQuantityTypeIdentifier.timeInDaylight.rawValue:
            return .minute()
        case HKQuantityTypeIdentifier.heartRate.rawValue,
             HKQuantityTypeIdentifier.restingHeartRate.rawValue,
             HKQuantityTypeIdentifier.walkingHeartRateAverage.rawValue,
             HKQuantityTypeIdentifier.heartRateRecoveryOneMinute.rawValue,
             HKQuantityTypeIdentifier.respiratoryRate.rawValue,
             HKQuantityTypeIdentifier.cyclingCadence.rawValue:
            return .count().unitDivided(by: .minute())
        case HKQuantityTypeIdentifier.heartRateVariabilitySDNN.rawValue,
             HKQuantityTypeIdentifier.runningGroundContactTime.rawValue:
            return .secondUnit(with: .milli)
        case HKQuantityTypeIdentifier.bodyMass.rawValue,
             HKQuantityTypeIdentifier.leanBodyMass.rawValue:
            return .gramUnit(with: .kilo)
        case HKQuantityTypeIdentifier.oxygenSaturation.rawValue,
             HKQuantityTypeIdentifier.bodyFatPercentage.rawValue,
             HKQuantityTypeIdentifier.walkingAsymmetryPercentage.rawValue,
             HKQuantityTypeIdentifier.walkingDoubleSupportPercentage.rawValue,
             HKQuantityTypeIdentifier.atrialFibrillationBurden.rawValue,
             HKQuantityTypeIdentifier.peripheralPerfusionIndex.rawValue,
             HKQuantityTypeIdentifier.appleWalkingSteadiness.rawValue,
             HKQuantityTypeIdentifier.bloodAlcoholContent.rawValue:
            return .percent()
        case HKQuantityTypeIdentifier.vo2Max.rawValue:
            return .literUnit(with: .milli).unitDivided(by: .gramUnit(with: .kilo).unitMultiplied(by: .minute()))
        case HKQuantityTypeIdentifier.bloodPressureSystolic.rawValue,
             HKQuantityTypeIdentifier.bloodPressureDiastolic.rawValue:
            return .millimeterOfMercury()
        case HKQuantityTypeIdentifier.bodyTemperature.rawValue,
             HKQuantityTypeIdentifier.basalBodyTemperature.rawValue,
             HKQuantityTypeIdentifier.appleSleepingWristTemperature.rawValue,
             HKQuantityTypeIdentifier.waterTemperature.rawValue:
            return .degreeCelsius()
        case HKQuantityTypeIdentifier.cyclingPower.rawValue,
             HKQuantityTypeIdentifier.cyclingFunctionalThresholdPower.rawValue,
             HKQuantityTypeIdentifier.runningPower.rawValue:
            return .watt()
        case HKQuantityTypeIdentifier.cyclingSpeed.rawValue,
             HKQuantityTypeIdentifier.runningSpeed.rawValue,
             HKQuantityTypeIdentifier.walkingSpeed.rawValue,
             HKQuantityTypeIdentifier.stairAscentSpeed.rawValue,
             HKQuantityTypeIdentifier.stairDescentSpeed.rawValue,
             HKQuantityTypeIdentifier.crossCountrySkiingSpeed.rawValue,
             HKQuantityTypeIdentifier.paddleSportsSpeed.rawValue,
             HKQuantityTypeIdentifier.rowingSpeed.rawValue:
            return .meter().unitDivided(by: .second())
        case HKQuantityTypeIdentifier.environmentalAudioExposure.rawValue,
             HKQuantityTypeIdentifier.headphoneAudioExposure.rawValue,
             HKQuantityTypeIdentifier.environmentalSoundReduction.rawValue:
            return .decibelAWeightedSoundPressureLevel()
        case HKQuantityTypeIdentifier.dietaryWater.rawValue:
            return .literUnit(with: .milli)
        case HKQuantityTypeIdentifier.dietaryProtein.rawValue,
             HKQuantityTypeIdentifier.dietaryCarbohydrates.rawValue,
             HKQuantityTypeIdentifier.dietaryFatTotal.rawValue,
             HKQuantityTypeIdentifier.dietaryFatSaturated.rawValue,
             HKQuantityTypeIdentifier.dietaryFatMonounsaturated.rawValue,
             HKQuantityTypeIdentifier.dietaryFatPolyunsaturated.rawValue,
             HKQuantityTypeIdentifier.dietaryFiber.rawValue,
             HKQuantityTypeIdentifier.dietarySugar.rawValue:
            return .gram()
        case HKQuantityTypeIdentifier.dietaryCaffeine.rawValue,
             HKQuantityTypeIdentifier.dietarySodium.rawValue,
             HKQuantityTypeIdentifier.dietaryPotassium.rawValue,
             HKQuantityTypeIdentifier.dietaryCalcium.rawValue,
             HKQuantityTypeIdentifier.dietaryIron.rawValue,
             HKQuantityTypeIdentifier.dietaryMagnesium.rawValue,
             HKQuantityTypeIdentifier.dietaryCholesterol.rawValue:
            return .gramUnit(with: .milli)
        default:
            return nil
        }
    }

    private func fetchRecentActivitySummaries(daysBack: Int) async throws -> [Trawl_Health_HealthActivitySummary] {
        let calendar = Calendar.current
        let now = Date()
        guard let startDate = calendar.date(byAdding: .day, value: -daysBack, to: now) else {
            return []
        }
        var startComponents = calendar.dateComponents([.era, .year, .month, .day], from: startDate)
        startComponents.calendar = calendar
        var endComponents = calendar.dateComponents([.era, .year, .month, .day], from: now)
        endComponents.calendar = calendar
        let predicate = HKQuery.predicate(forActivitySummariesBetweenStart: startComponents, end: endComponents)

        let rawSummaries: [HKActivitySummary] = try await withCheckedThrowingContinuation { continuation in
            let query = HKActivitySummaryQuery(predicate: predicate) { _, summaries, error in
                if let error {
                    continuation.resume(throwing: error)
                } else {
                    continuation.resume(returning: summaries ?? [])
                }
            }
            healthStore.execute(query)
        }

        return rawSummaries.compactMap { summary in
            let components = summary.dateComponents(for: calendar)
            guard let year = components.year, let month = components.month, let day = components.day else {
                return nil
            }
            var proto = Trawl_Health_HealthActivitySummary()
            proto.calendarDate = String(format: "%04d-%02d-%02d", year, month, day)
            proto.activeEnergyBurnedKilocalories = summary.activeEnergyBurned.doubleValue(for: .kilocalorie())
            proto.activeEnergyBurnedGoalKilocalories = summary.activeEnergyBurnedGoal.doubleValue(for: .kilocalorie())
            proto.appleExerciseTimeMinutes = summary.appleExerciseTime.doubleValue(for: .minute())
            proto.appleExerciseTimeGoalMinutes = summary.appleExerciseTimeGoal.doubleValue(for: .minute())
            proto.appleStandHours = summary.appleStandHours.doubleValue(for: .count())
            proto.appleStandHoursGoal = summary.appleStandHoursGoal.doubleValue(for: .count())
            return proto
        }
        .sorted { $0.calendarDate < $1.calendarDate }
    }

    private static func convertWorkout(_ workout: HKWorkout) -> Trawl_Health_HealthWorkout {
        let zone = timeZone(for: workout)
        var proto = Trawl_Health_HealthWorkout()
        proto.healthkitSampleUuid = workout.uuid.uuidString
        proto.healthkitWorkoutActivityTypeName = workoutActivityName(workout.workoutActivityType)
        proto.startTime = Google_Protobuf_Timestamp(date: workout.startDate)
        proto.endTime = Google_Protobuf_Timestamp(date: workout.endDate)
        proto.durationSeconds = workout.duration
        proto.sourceName = workout.sourceRevision.source.name
        proto.sourceVersion = workout.sourceRevision.version ?? ""
        proto.device = workout.device?.name ?? ""
        proto.utcOffsetSeconds = Int32(zone.secondsFromGMT(for: workout.startDate))
        proto.metadataEntries = convertMetadata(workout.metadata)

        if let energy = workout.statistics(for: HKQuantityType(.activeEnergyBurned))?.sumQuantity()?.doubleValue(for: .kilocalorie()) {
            proto.totalEnergyBurnedKilocalories = energy
        }
        if let distance = workout.statistics(for: HKQuantityType(.distanceWalkingRunning))?.sumQuantity()
            ?? workout.statistics(for: HKQuantityType(.distanceCycling))?.sumQuantity()
            ?? workout.statistics(for: HKQuantityType(.distanceSwimming))?.sumQuantity()
            ?? workout.statistics(for: HKQuantityType(.distanceRowing))?.sumQuantity()
            ?? workout.statistics(for: HKQuantityType(.distancePaddleSports))?.sumQuantity()
            ?? workout.statistics(for: HKQuantityType(.distanceCrossCountrySkiing))?.sumQuantity()
            ?? workout.statistics(for: HKQuantityType(.distanceDownhillSnowSports))?.sumQuantity() {
            proto.totalDistanceMeters = distance.doubleValue(for: .meter())
        }
        if let avgHR = workout.statistics(for: HKQuantityType(.heartRate))?.averageQuantity()?.doubleValue(for: .count().unitDivided(by: .minute())) {
            proto.averageHeartRateBeatsPerMinute = avgHR
        }
        if let maxHR = workout.statistics(for: HKQuantityType(.heartRate))?.maximumQuantity()?.doubleValue(for: .count().unitDivided(by: .minute())) {
            proto.maxHeartRateBeatsPerMinute = maxHR
        }
        if let avgPower = workout.statistics(for: HKQuantityType(.cyclingPower))?.averageQuantity()?.doubleValue(for: .watt())
            ?? workout.statistics(for: HKQuantityType(.runningPower))?.averageQuantity()?.doubleValue(for: .watt()) {
            proto.averagePowerWatts = avgPower
        }
        if let avgCadence = workout.statistics(for: HKQuantityType(.cyclingCadence))?.averageQuantity()?.doubleValue(for: .count().unitDivided(by: .minute())) {
            proto.averageCadence = avgCadence
        }
        if let avgSpeed = workout.statistics(for: HKQuantityType(.cyclingSpeed))?.averageQuantity()?.doubleValue(for: .meter().unitDivided(by: .second()))
            ?? workout.statistics(for: HKQuantityType(.runningSpeed))?.averageQuantity()?.doubleValue(for: .meter().unitDivided(by: .second())) {
            proto.averageSpeedMetersPerSecond = avgSpeed
        }
        return proto
    }

    private static func convertSleepSession(_ sample: HKCategorySample) -> Trawl_Health_HealthSleepSession {
        let zone = timeZone(for: sample)
        var proto = Trawl_Health_HealthSleepSession()
        proto.healthkitSampleUuid = sample.uuid.uuidString
        proto.startTime = Google_Protobuf_Timestamp(date: sample.startDate)
        proto.endTime = Google_Protobuf_Timestamp(date: sample.endDate)
        proto.sleepStage = convertSleepStage(sample.value)
        proto.sourceName = sample.sourceRevision.source.name
        proto.sourceVersion = sample.sourceRevision.version ?? ""
        proto.device = sample.device?.name ?? ""
        proto.utcOffsetSeconds = Int32(zone.secondsFromGMT(for: sample.startDate))
        return proto
    }

    private static func convertSleepStage(_ value: Int) -> Trawl_Health_HealthSleepStage {
        switch HKCategoryValueSleepAnalysis(rawValue: value) {
        case .inBed: .inBed
        case .asleepUnspecified: .asleepUnspecified
        case .awake: .awake
        case .asleepCore: .asleepCore
        case .asleepDeep: .asleepDeep
        case .asleepREM: .asleepRem
        default: .unspecified
        }
    }

    private static func convertElectrocardiogram(_ ecg: HKElectrocardiogram) -> Trawl_Health_HealthElectrocardiogram {
        let zone = timeZone(for: ecg)
        var proto = Trawl_Health_HealthElectrocardiogram()
        proto.referenceIdentifier = ecg.uuid.uuidString
        proto.classification = ecgClassificationName(ecg.classification)
        if let heartRate = ecg.averageHeartRate?.doubleValue(for: .count().unitDivided(by: .minute())) {
            proto.averageHeartRateBeatsPerMinute = heartRate
        }
        if let frequency = ecg.samplingFrequency?.doubleValue(for: .hertz()) {
            proto.samplingFrequencyHertz = frequency
        }
        proto.voltageMeasurementCount = Int32(ecg.numberOfVoltageMeasurements)
        proto.symptomsStatus = ecgSymptomsName(ecg.symptomsStatus)
        proto.sourceName = ecg.sourceRevision.source.name
        proto.sourceVersion = ecg.sourceRevision.version ?? ""
        proto.device = ecg.device?.name ?? ""
        proto.recordedTime = Google_Protobuf_Timestamp(date: ecg.startDate)
        proto.utcOffsetSeconds = Int32(zone.secondsFromGMT(for: ecg.startDate))
        proto.metadataEntries = convertMetadata(ecg.metadata)
        return proto
    }

    private static func convertGenericSample(
        _ sample: HKSample,
        canonicalUnit: HKUnit?
    ) -> Trawl_Health_HealthSample? {
        let zone = timeZone(for: sample)
        var proto = Trawl_Health_HealthSample()
        proto.healthkitSampleUuid = sample.uuid.uuidString
        proto.healthkitTypeIdentifier = sample.sampleType.identifier
        proto.sourceName = sample.sourceRevision.source.name
        proto.sourceVersion = sample.sourceRevision.version ?? ""
        proto.device = sample.device?.name ?? ""
        proto.startTime = Google_Protobuf_Timestamp(date: sample.startDate)
        proto.endTime = Google_Protobuf_Timestamp(date: sample.endDate)
        proto.utcOffsetSeconds = Int32(zone.secondsFromGMT(for: sample.startDate))
        proto.calendarDate = localCalendarDateString(sample.startDate, timeZone: zone)
        proto.metadataEntries = convertMetadata(sample.metadata)

        switch sample {
        case let quantity as HKQuantitySample:
            guard let canonicalUnit, quantity.quantity.is(compatibleWith: canonicalUnit) else {
                return nil
            }
            let numeric = quantity.quantity.doubleValue(for: canonicalUnit)
            guard numeric.isFinite else { return nil }
            proto.numericValue = numeric
            proto.rawValue = formatCanonicalNumeric(numeric)
            proto.unit = canonicalUnit.unitString
        case let category as HKCategorySample:
            proto.rawValue = categoryValueName(typeIdentifier: category.categoryType.identifier, value: category.value)
            proto.numericValue = Double(category.value)
        default:
            break
        }
        return proto
    }

    private static func formatCanonicalNumeric(_ value: Double) -> String {
        if value.rounded() == value, abs(value) < 1e15 {
            return String(Int64(value))
        }
        return String(format: "%.6g", value)
    }

    private static func convertMetadata(_ metadata: [String: Any]?) -> [Trawl_Health_HealthMetadataEntry] {
        guard let metadata, !metadata.isEmpty else { return [] }
        return metadata.keys.sorted().map { key in
            var entry = Trawl_Health_HealthMetadataEntry()
            entry.key = key
            if let date = metadata[key] as? Date {
                entry.value = date.formatted(.iso8601)
            } else {
                entry.value = String(describing: metadata[key] ?? "")
            }
            return entry
        }
    }

    private static func timeZone(for sample: HKSample) -> TimeZone {
        if let identifier = sample.metadata?[HKMetadataKeyTimeZone] as? String,
           let parsed = TimeZone(identifier: identifier) {
            return parsed
        }
        return .current
    }

    private static func localCalendarDateString(_ date: Date, timeZone: TimeZone) -> String {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = timeZone
        let parts = calendar.dateComponents([.year, .month, .day], from: date)
        return String(format: "%04d-%02d-%02d", parts.year ?? 0, parts.month ?? 0, parts.day ?? 0)
    }

    private static func sha256Hex(_ data: Data) -> String {
        SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
    }

    private static func categoryValueName(typeIdentifier: String, value: Int) -> String {
        let shortName = String(typeIdentifier.dropFirst("HKCategoryTypeIdentifier".count))
        switch shortName {
        case "AppleStandHour":
            switch HKCategoryValueAppleStandHour(rawValue: value) {
            case .stood: return "stood"
            case .idle: return "idle"
            default: return String(value)
            }
        case "MindfulSession",
             "HighHeartRateEvent",
             "LowHeartRateEvent",
             "IrregularHeartRhythmEvent",
             "SleepApneaEvent",
             "HypertensionEvent",
             "HandwashingEvent",
             "ToothbrushingEvent":
            return value == HKCategoryValue.notApplicable.rawValue ? "recorded" : String(value)
        case "LowCardioFitnessEvent":
            return value == HKCategoryValueLowCardioFitnessEvent.lowFitness.rawValue ? "lowFitness" : String(value)
        case "EnvironmentalAudioExposureEvent":
            return value == HKCategoryValueEnvironmentalAudioExposureEvent.momentaryLimit.rawValue ? "momentaryLimit" : String(value)
        case "HeadphoneAudioExposureEvent":
            return value == HKCategoryValueHeadphoneAudioExposureEvent.sevenDayLimit.rawValue ? "sevenDayLimit" : String(value)
        case "AppleWalkingSteadinessEvent":
            switch HKCategoryValueAppleWalkingSteadinessEvent(rawValue: value) {
            case .initialLow: return "initialLow"
            case .initialVeryLow: return "initialVeryLow"
            case .repeatLow: return "repeatLow"
            case .repeatVeryLow: return "repeatVeryLow"
            default: return String(value)
            }
        case "MenstrualFlow":
            switch HKCategoryValueVaginalBleeding(rawValue: value) {
            case .unspecified: return "unspecified"
            case .light: return "light"
            case .medium: return "medium"
            case .heavy: return "heavy"
            case .none?: return "none"
            default: return String(value)
            }
        case "AppetiteChanges":
            switch HKCategoryValueAppetiteChanges(rawValue: value) {
            case .unspecified: return "unspecified"
            case .noChange: return "noChange"
            case .decreased: return "decreased"
            case .increased: return "increased"
            default: return String(value)
            }
        case "Presence", "SleepChanges", "MemoryLapse", "MoodChanges", "DrySkin", "HairLoss", "LossOfSmell", "LossOfTaste", "VaginalDryness":
            switch HKCategoryValuePresence(rawValue: value) {
            case .present: return "present"
            case .notPresent: return "notPresent"
            default: return String(value)
            }
        default:
            switch HKCategoryValueSeverity(rawValue: value) {
            case .unspecified: return "unspecified"
            case .notPresent: return "notPresent"
            case .mild: return "mild"
            case .moderate: return "moderate"
            case .severe: return "severe"
            default: return String(value)
            }
        }
    }

    private static func ecgClassificationName(_ classification: HKElectrocardiogram.Classification) -> String {
        switch classification {
        case .sinusRhythm: "sinusRhythm"
        case .atrialFibrillation: "atrialFibrillation"
        case .inconclusiveLowHeartRate: "inconclusiveLowHeartRate"
        case .inconclusiveHighHeartRate: "inconclusiveHighHeartRate"
        case .inconclusivePoorReading: "inconclusivePoorReading"
        case .inconclusiveOther: "inconclusiveOther"
        default: "notSet"
        }
    }

    private static func ecgSymptomsName(_ status: HKElectrocardiogram.SymptomsStatus) -> String {
        switch status {
        case .none: "none"
        case .present: "present"
        default: "notSet"
        }
    }

    private static func workoutActivityName(_ type: HKWorkoutActivityType) -> String {
        switch type {
        case .americanFootball: "americanFootball"
        case .archery: "archery"
        case .australianFootball: "australianFootball"
        case .badminton: "badminton"
        case .barre: "barre"
        case .baseball: "baseball"
        case .basketball: "basketball"
        case .bowling: "bowling"
        case .boxing: "boxing"
        case .cardioDance: "cardioDance"
        case .climbing: "climbing"
        case .cooldown: "cooldown"
        case .coreTraining: "coreTraining"
        case .cricket: "cricket"
        case .crossCountrySkiing: "crossCountrySkiing"
        case .crossTraining: "crossTraining"
        case .curling: "curling"
        case .cycling: "cycling"
        case .discSports: "discSports"
        case .downhillSkiing: "downhillSkiing"
        case .elliptical: "elliptical"
        case .equestrianSports: "equestrianSports"
        case .fencing: "fencing"
        case .fishing: "fishing"
        case .fitnessGaming: "fitnessGaming"
        case .flexibility: "flexibility"
        case .functionalStrengthTraining: "functionalStrengthTraining"
        case .golf: "golf"
        case .gymnastics: "gymnastics"
        case .handCycling: "handCycling"
        case .handball: "handball"
        case .highIntensityIntervalTraining: "highIntensityIntervalTraining"
        case .hiking: "hiking"
        case .hockey: "hockey"
        case .hunting: "hunting"
        case .jumpRope: "jumpRope"
        case .kickboxing: "kickboxing"
        case .lacrosse: "lacrosse"
        case .martialArts: "martialArts"
        case .mindAndBody: "mindAndBody"
        case .mixedCardio: "mixedCardio"
        case .paddleSports: "paddleSports"
        case .pickleball: "pickleball"
        case .pilates: "pilates"
        case .play: "play"
        case .preparationAndRecovery: "preparationAndRecovery"
        case .racquetball: "racquetball"
        case .rowing: "rowing"
        case .rugby: "rugby"
        case .running: "running"
        case .sailing: "sailing"
        case .skatingSports: "skatingSports"
        case .snowSports: "snowSports"
        case .snowboarding: "snowboarding"
        case .soccer: "soccer"
        case .socialDance: "socialDance"
        case .softball: "softball"
        case .squash: "squash"
        case .stairClimbing: "stairClimbing"
        case .stairs: "stairs"
        case .stepTraining: "stepTraining"
        case .surfingSports: "surfingSports"
        case .swimBikeRun: "swimBikeRun"
        case .swimming: "swimming"
        case .tableTennis: "tableTennis"
        case .taiChi: "taiChi"
        case .tennis: "tennis"
        case .trackAndField: "trackAndField"
        case .traditionalStrengthTraining: "traditionalStrengthTraining"
        case .transition: "transition"
        case .underwaterDiving: "underwaterDiving"
        case .volleyball: "volleyball"
        case .walking: "walking"
        case .waterFitness: "waterFitness"
        case .waterPolo: "waterPolo"
        case .waterSports: "waterSports"
        case .wheelchairRunPace: "wheelchairRunPace"
        case .wheelchairWalkPace: "wheelchairWalkPace"
        case .wrestling: "wrestling"
        case .yoga: "yoga"
        default: "other"
        }
    }

    public static func humanLabel(for identifier: String) -> String {
        var name = identifier
        for prefix in [
            "HKQuantityTypeIdentifier",
            "HKCategoryTypeIdentifier",
            "HKDataTypeIdentifier",
            "HKWorkoutTypeIdentifier",
        ] where name.hasPrefix(prefix) {
            name = String(name.dropFirst(prefix.count))
        }
        if name.isEmpty { return "Workouts" }
        if name.hasPrefix("Apple"), name.count > 5 { name = String(name.dropFirst(5)) }
        if name == "Electrocardiogram" { return "ECG" }
        var words: [String] = []
        var current = ""
        let chars = Array(name)
        for (i, ch) in chars.enumerated() {
            let prev = i > 0 ? chars[i - 1] : nil
            let next = i + 1 < chars.count ? chars[i + 1] : nil
            if !current.isEmpty && (
                (ch.isUppercase && (prev?.isLowercase == true || next?.isLowercase == true))
                || (ch.isNumber && prev?.isLetter == true && !current.allSatisfy(\.isUppercase))
            ) {
                words.append(current)
                current = ""
            }
            current.append(ch)
        }
        words.append(current)
        return words.joined(separator: " ")
    }
}
#endif
