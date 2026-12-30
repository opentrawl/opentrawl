import CryptoKit
import Foundation
import SwiftProtobuf
import TrawlClient

#if canImport(HealthKit)
import HealthKit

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
    public var historyPausedForUpload: Bool = false
}

private enum HealthKitConversionError: LocalizedError {
    case invalidDay
    case invalidSample

    var errorDescription: String? {
        switch self {
        case .invalidDay: "Invalid HealthKit calendar date"
        case .invalidSample: "Cannot convert HealthKit sample with its reporting unit"
        }
    }
}

/// A filtered query delivers recent readings while the unfiltered query
/// catches up. The latter remains the source of truth for changes and deletions.
public struct HealthKitExportCollector: Sendable {
    public let healthStore: HKHealthStore
    public let deviceName: String

    private static let dailyHistoryDays = 3650
    private static let maximumPendingBatchesForBackfill = 64
    public static let resumeHistoryBelowPendingBatchCount = maximumPendingBatchesForBackfill / 2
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
    // StepCount) streamed in bounded chunks after Tier 1 is already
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

    /// Read the pulse series alongside workouts before other high-volume samples.
    public static var priorityOrderedSampleTypes: [HKSampleType] {
        var types: [HKSampleType] = [
            HKObjectType.workoutType(),
            HKQuantityType(.heartRate),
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
        onDrainCheckpoint: (@Sendable () async -> Void)? = nil
    ) async throws -> HealthKitCollectionPassResult {
        let clock = ContinuousClock()
        let started = clock.now
        let orderedTypes = Self.priorityOrderedSampleTypes
        try Task.checkCancellation()
        var schedule = try await anchorStore.readSchedule()
        var result = HealthKitCollectionPassResult()
        var liveRecordsSinceFlush = 0
        var liveBytesSinceFlush = 0
        var historicalRecordsSinceFlush = 0
        var historicalBytesSinceFlush = 0
        var hasUnflushedLive = false
        var hasUnflushedHistorical = false

        func flushStagedLane(_ historical: Bool, notifyDrain: Bool) async throws {
            if historical {
                guard hasUnflushedHistorical else { return }
                try await outbox.markReadyForUpload(historical: true)
                historicalRecordsSinceFlush = 0
                historicalBytesSinceFlush = 0
                hasUnflushedHistorical = false
            } else {
                guard hasUnflushedLive else { return }
                try await outbox.markReadyForUpload(historical: false)
                liveRecordsSinceFlush = 0
                liveBytesSinceFlush = 0
                hasUnflushedLive = false
            }
            if notifyDrain { await onDrainCheckpoint?() }
        }

        func stageIntoOutbox(_ batch: Trawl_Health_HealthKitExportBatch, historical: Bool) async throws {
            let records = MobileIngestLog.healthRecordCount(in: batch)
            let bytes = try await outbox.stage(batch, historical: historical)
            guard records > 0 || batch.hasStatisticsWindow else { return }
            result.spooledBatchCount += 1
            if historical {
                historicalRecordsSinceFlush += records
                historicalBytesSinceFlush += bytes
                hasUnflushedHistorical = true
                if historicalRecordsSinceFlush >= Self.maximumRecordsPerUploadedBatch
                    || historicalBytesSinceFlush >= Self.maximumEstimatedBytesPerUploadedBatch {
                    try await flushStagedLane(true, notifyDrain: true)
                }
            } else {
                liveRecordsSinceFlush += records
                liveBytesSinceFlush += bytes
                hasUnflushedLive = true
                if liveRecordsSinceFlush >= Self.maximumRecordsPerUploadedBatch
                    || liveBytesSinceFlush >= Self.maximumEstimatedBytesPerUploadedBatch {
                    try await flushStagedLane(false, notifyDrain: true)
                }
            }
        }

        func recordReadFailure(_ error: Error, for identifier: String) async throws {
            try Task.checkCancellation()
            if let healthError = error as? HKError {
                if healthError.code == .errorDatabaseInaccessible {
                    result.waitingForDeviceUnlock = true
                }
            } else if !(error is HealthKitConversionError) {
                // Outbox and checkpoint failures must reach the caller.
                throw error
            }
            result.moreHistoryRemaining = true
            await diagnosticLog?.record(category: "health", message: "\(identifier) deferred: \(error.localizedDescription)")
        }

        func spoolSnapshots(_ snapshots: [Trawl_Health_HealthKitExportBatch], key: String, fullHistory: Bool) async throws {
            let digest = try snapshots.map { Self.sha256Hex(try $0.serializedData()) }.joined()
            let changed = await anchorStore.readSnapshotDigest(named: key) != digest
            for var batch in snapshots where changed {
                batch.exportedAt = Google_Protobuf_Timestamp(date: Date())
                batch.deviceName = deviceName
                try await stageIntoOutbox(batch, historical: false)
                result.readDailyMetricDayCount += batch.dailyMetrics.count
                result.readActivitySummaryCount += batch.activitySummaries.count
            }
            if changed || fullHistory {
                try await anchorStore.saveSnapshotDigest(digest, named: key)
            }
        }

        func fullHistoryDue(_ key: String) async -> Bool {
            guard !reconcileFullDailyHistory,
                  let lastRead = await anchorStore.snapshotDigestModificationDate(named: key) else { return true }
            return Date().timeIntervalSince(lastRead) >= 7 * 24 * 60 * 60
        }

        func collectDailyMetrics(fullHistory: Bool) async throws {
            let key = fullHistory ? "daily-statistics-full" : "daily-statistics-recent"
            do {
                let windows = try await fetchDailyStatisticsWindows(
                    daysBack: fullHistory ? Self.dailyHistoryDays : 14, anchorStore: anchorStore
                )
                try await spoolSnapshots(windows, key: key, fullHistory: fullHistory)
            } catch {
                try await recordReadFailure(error, for: key)
            }
        }

        await diagnosticLog?.record(category: "health", message: "collection started types=\(orderedTypes.count) backfilling=\(schedule.recentQueries.count)")
        func collectSnapshots() async throws {
            do {
                let fullHistory = await fullHistoryDue("activity-summaries-full")
                var snapshot = Trawl_Health_HealthKitExportBatch()
                snapshot.activitySummaries = try await fetchActivitySummaries(fullHistory: fullHistory)
                let key = fullHistory ? "activity-summaries-full" : "activity-summaries-recent"
                try await spoolSnapshots(snapshot.activitySummaries.isEmpty ? [] : [snapshot], key: key, fullHistory: fullHistory)
            } catch {
                try await recordReadFailure(error, for: "activity summaries")
            }
            if !result.waitingForDeviceUnlock {
                try await collectDailyMetrics(fullHistory: false)
            }
        }

        func collectPage(for type: HKSampleType, historical: Bool) async throws -> Bool {
            let identifier = type.identifier
            var recentIndex = schedule.recentQueries.firstIndex { $0.typeIdentifier == identifier }
            let (page, recent) = try await readPage(
                type, anchorStore: anchorStore, historical: historical,
                recent: recentIndex.map { schedule.recentQueries[$0] }
            )
            if let recent, recentIndex == nil {
                // Even if this recent page fails conversion, the independent
                // unfiltered query can keep collecting earlier records.
                recentIndex = schedule.recentQueries.endIndex
                schedule.recentQueries.append(recent)
            }
            if !page.addedSamples.isEmpty || !page.deletedObjects.isEmpty {
                let unit = page.addedSamples.isEmpty ? nil : try await resolveUnit(for: type)
                let batches = try buildBatches(
                    from: page.addedSamples,
                    canonicalUnit: unit,
                    deletedUUIDs: page.deletedObjects.map(\.uuid.uuidString)
                )
                for batch in batches {
                    try await stageIntoOutbox(batch, historical: historical)
                    result.readSampleCount += batch.samples.count
                    result.readWorkoutCount += batch.workouts.count
                    result.readSleepSessionCount += batch.sleepSessions.count
                    result.readElectrocardiogramCount += batch.electrocardiograms.count
                    result.deletedSampleCount += batch.deletedHealthkitSampleUuids.count
                }
            }

            let encoded = try NSKeyedArchiver.archivedData(withRootObject: page.newAnchor, requiringSecureCoding: true)
            if let recent, let recentIndex {
                if recent.anchorData != encoded {
                    schedule.recentQueries[recentIndex].anchorData = encoded
                    try await anchorStore.saveSchedule(schedule)
                }
            } else {
                try await anchorStore.saveAnchorData(encoded, forTypeIdentifier: identifier)
            }
            return page.addedSamples.count + page.deletedObjects.count >= Self.maximumRecordsPerUploadedBatch
        }

        do {
            // Rotate interrupted sweeps and reserve some of each short wake for
            // history. A busy sensor gets one page per round, like every other type.
            let start = orderedTypes.firstIndex { $0.identifier == schedule.nextLiveTypeIdentifier } ?? 0
            var liveQueue = Array(orderedTypes[start...] + orderedTypes[..<start])
            let previousStart = schedule.nextLiveTypeIdentifier
            schedule.nextLiveTypeIdentifier = nil
            // On a fresh sweep, spool the workout and its first page of readings
            // before statistics. Keep interrupted sweeps fair and snapshots current.
            var snapshotsDue = true
            while let type = liveQueue.first {
                try Task.checkCancellation()
                if snapshotsDue && (start != 0 || (type != HKObjectType.workoutType() && type != HKQuantityType(.heartRate))) {
                    snapshotsDue = false
                    try await collectSnapshots()
                }
                if result.waitingForDeviceUnlock || timeBudget.map({ clock.now - started >= $0 * 4 / 5 }) == true {
                    schedule.nextLiveTypeIdentifier = type.identifier
                    result.moreHistoryRemaining = true
                    break
                }
                liveQueue.removeFirst()
                do {
                    if try await collectPage(for: type, historical: false) { liveQueue.append(type) }
                } catch {
                    try await recordReadFailure(error, for: type.identifier)
                    if result.waitingForDeviceUnlock {
                        schedule.nextLiveTypeIdentifier = type.identifier
                        break
                    }
                }
            }
            if previousStart != schedule.nextLiveTypeIdentifier {
                try await anchorStore.saveSchedule(schedule)
            }

            if snapshotsDue && !result.waitingForDeviceUnlock {
                try await collectSnapshots()
            }

            // The ten-year statistics scan takes up to 20 seconds on device.
            if !result.waitingForDeviceUnlock, await fullHistoryDue("daily-statistics-full") {
                if timeBudget.map({ $0 - (clock.now - started) >= .seconds(20) }) ?? true {
                    try await collectDailyMetrics(fullHistory: true)
                } else {
                    result.moreHistoryRemaining = true
                }
            }

            try await flushStagedLane(false, notifyDrain: false)

            var deferredTypes = Set<String>()
            while !result.waitingForDeviceUnlock,
                  let index = schedule.recentQueries.firstIndex(where: { !deferredTypes.contains($0.typeIdentifier) }) {
                try Task.checkCancellation()
                if await outbox.currentSummary().pendingBatchCount >= Self.maximumPendingBatchesForBackfill {
                    result.historyPausedForUpload = true
                    break
                }
                if timeBudget.map({ clock.now - started >= $0 }) == true { break }
                let query = schedule.recentQueries[index]
                guard let type = orderedTypes.first(where: { $0.identifier == query.typeIdentifier }) else {
                    deferredTypes.insert(query.typeIdentifier)
                    continue
                }
                var more = true
                do {
                    more = try await collectPage(for: type, historical: true)
                } catch {
                    try await recordReadFailure(error, for: type.identifier)
                    deferredTypes.insert(type.identifier)
                }
                schedule.recentQueries.remove(at: index)
                if more { schedule.recentQueries.append(query) }
                try await anchorStore.saveSchedule(schedule)
            }
            try await flushStagedLane(true, notifyDrain: false)
        } catch {
            if hasUnflushedLive { try? await outbox.markReadyForUpload(historical: false) }
            if hasUnflushedHistorical { try? await outbox.markReadyForUpload(historical: true) }
            throw error
        }
        if !schedule.recentQueries.isEmpty { result.moreHistoryRemaining = true }
        let summary = await outbox.currentSummary()
        await diagnosticLog?.record(
            category: "health",
            message: "collection finished staged=\(result.spooledBatchCount) pendingBatches=\(summary.pendingBatchCount) samples=\(result.readSampleCount) deleted=\(result.deletedSampleCount) backfilling=\(schedule.recentQueries.count) locked=\(result.waitingForDeviceUnlock) pausedForUpload=\(result.historyPausedForUpload) more=\(result.moreHistoryRemaining)"
        )
        return result
    }

    private static func decodeAnchor(_ data: Data) throws -> HKQueryAnchor {
        guard let anchor = try NSKeyedUnarchiver.unarchivedObject(ofClass: HKQueryAnchor.self, from: data) else {
            throw CocoaError(.coderReadCorrupt)
        }
        return anchor
    }

    /// Never reuse a date-filtered anchor for the unfiltered query. Probe new
    /// types with one record so empty types finish without a second query.
    private func readPage(
        _ type: HKSampleType,
        anchorStore: HealthKitAnchorStore,
        historical: Bool,
        recent: HealthKitCollectionSchedule.RecentQuery?
    ) async throws -> (HKAnchoredObjectQueryDescriptor<HKSample>.Result, HealthKitCollectionSchedule.RecentQuery?) {
        func query(
            anchorData: Data?, startDate: Date? = nil, limit: Int = Self.maximumRecordsPerUploadedBatch
        ) async throws -> HKAnchoredObjectQueryDescriptor<HKSample>.Result {
            let anchor = try anchorData.map(Self.decodeAnchor)
            let predicate = startDate.map { HKQuery.predicateForSamples(withStart: $0, end: nil) }
            return try await HKAnchoredObjectQueryDescriptor(
                predicates: [.sample(type: type, predicate: predicate)], anchor: anchor, limit: limit
            ).result(for: healthStore)
        }

        if historical || recent == nil {
            let anchor = try await anchorStore.readAnchorData(forTypeIdentifier: type.identifier)
            let limit = !historical && anchor == nil ? 1 : Self.maximumRecordsPerUploadedBatch
            let page = try await query(anchorData: anchor, limit: limit)
            if historical || page.addedSamples.count + page.deletedObjects.count < limit {
                return (page, nil)
            }
        }
        let window = recent ?? .init(typeIdentifier: type.identifier, startDate: Date().addingTimeInterval(-24 * 60 * 60))
        return (try await query(anchorData: window.anchorData, startDate: window.startDate), window)
    }

    // MARK: Source-priority deduplicated daily statistics

    private struct DailyStatisticQuery {
        let statistic: Trawl_Health_HealthStatistic
        let type: HKQuantityType
        let options: HKStatisticsOptions
        let unit: HKUnit

        init(_ statistic: Trawl_Health_HealthStatistic, _ type: HKQuantityTypeIdentifier, _ options: HKStatisticsOptions, _ unit: HKUnit) {
            self.statistic = statistic
            self.type = HKQuantityType(type)
            self.options = options
            self.unit = unit
        }
    }

    private func fetchDailyStatisticsWindows(
        daysBack: Int, anchorStore: HealthKitAnchorStore
    ) async throws -> [Trawl_Health_HealthKitExportBatch] {
        let queries: [DailyStatisticQuery] = [
            .init(.stepCount, .stepCount, .cumulativeSum, .count()),
            .init(.activeEnergyBurnedKilocalories, .activeEnergyBurned, .cumulativeSum, .kilocalorie()),
            .init(.exerciseMinutes, .appleExerciseTime, .cumulativeSum, .minute()),
            .init(.walkingRunningDistanceMeters, .distanceWalkingRunning, .cumulativeSum, .meter()),
            .init(.flightsClimbed, .flightsClimbed, .cumulativeSum, .count()),
            .init(.restingHeartRateBeatsPerMinute, .restingHeartRate, .discreteAverage, .count().unitDivided(by: .minute())),
            .init(.heartRateVariabilitySdnnMilliseconds, .heartRateVariabilitySDNN, .discreteAverage, .secondUnit(with: .milli)),
        ]
        let limitedAccess: [HKObjectType: Date]
        if #available(iOS 27, macOS 27, *) {
            limitedAccess = try await healthStore.earliestAuthorizedSampleDate(for: Set(queries.map(\.type)))
        } else {
            limitedAccess = [:]
        }

        // A limited grant can start part-way through a day. That incomplete
        // bucket cannot replace the total from an earlier, wider grant.
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = .current
        let now = Date()
        let today = calendar.startOfDay(for: now)
        guard let requestedStart = calendar.date(byAdding: .day, value: -daysBack, to: today),
              let historyStart = calendar.date(byAdding: .day, value: -Self.dailyHistoryDays, to: today) else {
            throw HealthKitConversionError.invalidDay
        }
        let earliest = max(historyStart, healthStore.earliestPermittedSampleDate())
        var windows: [Date: [DailyStatisticRead]] = [:]
        for query in queries {
            try Task.checkCancellation()
            let accessStart = max(earliest, limitedAccess[query.type] ?? earliest)
            guard let day = calendar.dateInterval(of: .day, for: accessStart) else {
                throw HealthKitConversionError.invalidDay
            }
            let firstDay = accessStart == day.start ? day.start : day.end
            var start = max(firstDay, requestedStart)
            guard start <= today else { continue }
            do {
                let readings = try await fetchDailyStatistics(query, startDate: start, endDate: now, anchorDate: today)
                if readings.isEmpty, limitedAccess[query.type] == nil {
                    guard let confirmedStart = try await confirmedEmptyWindowStart(
                        query.type, requestedStart: start, firstDay: firstDay, anchorStore: anchorStore
                    ) else { continue }
                    start = confirmedStart
                }
                windows[start, default: []].append(DailyStatisticRead(statistic: query.statistic, readings: readings))
            } catch let error as HKError where [.errorAuthorizationDenied, .errorAuthorizationNotDetermined, .errorNoData].contains(error.code) {
                continue
            }
        }

        var snapshots: [Trawl_Health_HealthKitExportBatch] = []
        for start in windows.keys.sorted() {
            var window = Trawl_Health_HealthStatisticsWindow()
            window.firstCalendarDate = Self.localCalendarDateString(start, timeZone: calendar.timeZone)
            window.lastCalendarDate = Self.localCalendarDateString(today, timeZone: calendar.timeZone)
            window.timeZoneIdentifier = calendar.timeZone.identifier
            var days: [String: Trawl_Health_HealthDailyMetrics] = [:]
            for read in windows[start] ?? [] {
                window.authoritativeStatistics.append(read.statistic)
                for (date, value) in read.readings {
                    let key = Self.localCalendarDateString(date, timeZone: calendar.timeZone)
                    var day = days[key] ?? Trawl_Health_HealthDailyMetrics()
                    day.calendarDate = key
                    day.statisticsTimeZoneIdentifier = window.timeZoneIdentifier
                    switch read.statistic {
                    case .stepCount: day.stepCount = Int64(value.rounded())
                    case .activeEnergyBurnedKilocalories: day.activeEnergyBurnedKilocalories = value
                    case .exerciseMinutes: day.exerciseMinutes = value
                    case .walkingRunningDistanceMeters: day.walkingRunningDistanceMeters = value
                    case .flightsClimbed: day.flightsClimbed = Int64(value.rounded())
                    case .restingHeartRateBeatsPerMinute: day.restingHeartRateBeatsPerMinute = value
                    case .heartRateVariabilitySdnnMilliseconds: day.heartRateVariabilitySdnnMilliseconds = value
                    case .unspecified, .UNRECOGNIZED: throw HealthKitConversionError.invalidSample
                    }
                    days[key] = day
                }
            }
            guard !window.authoritativeStatistics.isEmpty else { continue }
            var batch = Trawl_Health_HealthKitExportBatch()
            batch.statisticsWindow = window
            batch.dailyMetrics = days.values.sorted { $0.calendarDate < $1.calendarDate }
            snapshots.append(batch)
        }
        return snapshots
    }

    private struct DailyStatisticRead {
        let statistic: Trawl_Health_HealthStatistic
        let readings: [(Date, Double)]
    }

    /// Denial also gives empty results. This app never writes samples, so
    /// another visible sample or a pending deletion proves read access.
    private func confirmedEmptyWindowStart(
        _ type: HKQuantityType, requestedStart: Date, firstDay: Date, anchorStore: HealthKitAnchorStore
    ) async throws -> Date? {
        let probe = HKSampleQueryDescriptor(
            predicates: [.quantitySample(type: type)], sortDescriptors: [], limit: 1
        )
        if let sample = try await probe.result(for: healthStore).first {
            return sample.startDate < requestedStart ? requestedStart : nil
        }
        // No samples are visible. Check for the last deletion before
        // the normal unfiltered pass commits its anchor and consumes it.
        guard let data = try await anchorStore.readAnchorData(forTypeIdentifier: type.identifier) else { return nil }
        let changes = HKAnchoredObjectQueryDescriptor(
            predicates: [.sample(type: type)], anchor: try Self.decodeAnchor(data), limit: 1
        )
        let page = try await changes.result(for: healthStore)
        return page.deletedObjects.isEmpty ? nil : firstDay
    }

    private func fetchDailyStatistics(
        _ query: DailyStatisticQuery,
        startDate: Date,
        endDate: Date,
        anchorDate: Date
    ) async throws -> [(Date, Double)] {
        let predicate = HKSamplePredicate.quantitySample(
            type: query.type,
            predicate: HKQuery.predicateForSamples(withStart: startDate, end: endDate, options: .strictStartDate)
        )
        let descriptor = HKStatisticsCollectionQueryDescriptor(
            predicate: predicate,
            options: query.options,
            anchorDate: anchorDate,
            intervalComponents: DateComponents(day: 1)
        )
        let collection: HKStatisticsCollection
        do {
            collection = try await descriptor.result(for: healthStore)
        } catch let error as HKError where error.code == .errorNoData {
            // Confirm the window really is empty. The caller separately
            // requires evidence of read access before clearing any totals.
            let probe = HKSampleQueryDescriptor(predicates: [predicate], sortDescriptors: [], limit: 1)
            guard try await probe.result(for: healthStore).isEmpty else { throw error }
            return []
        }
        return try collection.statistics().compactMap { statistics in
            guard statistics.startDate >= startDate, statistics.startDate <= endDate else { return nil }
            let quantity = query.options.contains(.cumulativeSum) ? statistics.sumQuantity() : statistics.averageQuantity()
            guard let quantity else { return nil }
            guard quantity.is(compatibleWith: query.unit) else { throw HealthKitConversionError.invalidSample }
            let value = quantity.doubleValue(for: query.unit)
            guard value.isFinite else { throw HealthKitConversionError.invalidSample }
            return (statistics.startDate, value)
        }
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
    ) throws -> [Trawl_Health_HealthKitExportBatch] {
        var result: [Trawl_Health_HealthKitExportBatch] = []
        var current = newEmptyBatch()
        var currentCount = 0
        var estimatedBytes = 128

        func flushIfNeeded(force: Bool = false) {
            guard currentCount > 0 else { return }
            if force || currentCount >= Self.maximumRecordsPerUploadedBatch || estimatedBytes >= Self.maximumEstimatedBytesPerUploadedBatch {
                result.append(current)
                current = newEmptyBatch()
                currentCount = 0
                estimatedBytes = 128
            }
        }

        for sample in samples {
            currentCount += 1
            switch sample {
            case let workout as HKWorkout:
                let converted = Self.convertWorkout(workout)
                current.workouts.append(converted)
                estimatedBytes += 512 + Self.estimatedMetadataBytes(converted.metadataEntries)
            case let ecg as HKElectrocardiogram:
                let converted = Self.convertElectrocardiogram(ecg)
                current.electrocardiograms.append(converted)
                estimatedBytes += 384 + Self.estimatedMetadataBytes(converted.metadataEntries)
            case let category as HKCategorySample
                where category.categoryType.identifier == HKCategoryTypeIdentifier.sleepAnalysis.rawValue:
                current.sleepSessions.append(Self.convertSleepSession(category))
                estimatedBytes += 192
            default:
                let converted = try Self.convertGenericSample(sample, canonicalUnit: canonicalUnit)
                current.samples.append(converted)
                estimatedBytes += 256 + Self.estimatedMetadataBytes(converted.metadataEntries)
            }
            flushIfNeeded()
        }

        for deletedUUID in deletedUUIDs {
            current.deletedHealthkitSampleUuids.append(deletedUUID)
            currentCount += 1
            estimatedBytes += 48
            flushIfNeeded()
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

    private func fetchActivitySummaries(fullHistory: Bool) async throws -> [Trawl_Health_HealthActivitySummary] {
        let calendar = Calendar(identifier: .gregorian)
        var predicate: NSPredicate?
        if !fullHistory {
            let today = Date()
            guard let start = calendar.date(byAdding: .day, value: -14, to: today) else {
                throw HealthKitConversionError.invalidDay
            }
            let fields: Set<Calendar.Component> = [.calendar, .era, .year, .month, .day]
            predicate = HKQuery.predicate(
                forActivitySummariesBetweenStart: calendar.dateComponents(fields, from: start),
                end: calendar.dateComponents(fields, from: today)
            )
        }
        let summaries = try await HKActivitySummaryQueryDescriptor(predicate: predicate).result(for: healthStore)
        return try summaries.map { summary in
            let components = summary.dateComponents(for: calendar)
            guard let year = components.year, let month = components.month, let day = components.day else {
                throw HealthKitConversionError.invalidDay
            }
            var proto = Trawl_Health_HealthActivitySummary()
            proto.calendarDate = String(format: "%04d-%02d-%02d", year, month, day)
            proto.activeEnergyBurnedKilocalories = summary.activeEnergyBurned.doubleValue(for: .kilocalorie())
            proto.activeEnergyBurnedGoalKilocalories = summary.activeEnergyBurnedGoal.doubleValue(for: .kilocalorie())
            proto.appleMoveTimeMinutes = summary.appleMoveTime.doubleValue(for: .minute())
            proto.appleMoveTimeGoalMinutes = summary.appleMoveTimeGoal.doubleValue(for: .minute())
            proto.appleExerciseTimeMinutes = summary.appleExerciseTime.doubleValue(for: .minute())
            if let goal = summary.exerciseTimeGoal {
                proto.appleExerciseTimeGoalMinutes = goal.doubleValue(for: .minute())
            }
            proto.appleStandHours = summary.appleStandHours.doubleValue(for: .count())
            if let goal = summary.standHoursGoal {
                proto.appleStandHoursGoal = goal.doubleValue(for: .count())
            }
            return proto
        }
        .sorted { $0.calendarDate < $1.calendarDate }
    }

    private static func convertWorkout(_ workout: HKWorkout) -> Trawl_Health_HealthWorkout {
        let (zone, fromDevice) = timeZone(for: workout)
        var proto = Trawl_Health_HealthWorkout()
        proto.healthkitSampleUuid = workout.uuid.uuidString
        proto.healthkitWorkoutActivityTypeName = workoutActivityName(workout.workoutActivityType)
        proto.startTime = Google_Protobuf_Timestamp(date: workout.startDate)
        proto.endTime = Google_Protobuf_Timestamp(date: workout.endDate)
        proto.durationSeconds = workout.duration
        proto.sourceName = workout.sourceRevision.source.name
        proto.sourceVersion = workout.sourceRevision.version ?? ""
        proto.device = workout.device?.name ?? ""
        proto.utcOffsetFromDeviceTimeZone = fromDevice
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
        let (zone, fromDevice) = timeZone(for: sample)
        var proto = Trawl_Health_HealthSleepSession()
        proto.healthkitSampleUuid = sample.uuid.uuidString
        proto.startTime = Google_Protobuf_Timestamp(date: sample.startDate)
        proto.endTime = Google_Protobuf_Timestamp(date: sample.endDate)
        proto.sleepStage = convertSleepStage(sample.value)
        proto.sourceName = sample.sourceRevision.source.name
        proto.sourceVersion = sample.sourceRevision.version ?? ""
        proto.device = sample.device?.name ?? ""
        proto.utcOffsetFromDeviceTimeZone = fromDevice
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
        let (zone, fromDevice) = timeZone(for: ecg)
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
        proto.utcOffsetFromDeviceTimeZone = fromDevice
        proto.utcOffsetSeconds = Int32(zone.secondsFromGMT(for: ecg.startDate))
        proto.metadataEntries = convertMetadata(ecg.metadata)
        return proto
    }

    private static func convertGenericSample(
        _ sample: HKSample,
        canonicalUnit: HKUnit?
    ) throws -> Trawl_Health_HealthSample {
        let (zone, fromDevice) = timeZone(for: sample)
        var proto = Trawl_Health_HealthSample()
        proto.healthkitSampleUuid = sample.uuid.uuidString
        proto.healthkitTypeIdentifier = sample.sampleType.identifier
        proto.sourceName = sample.sourceRevision.source.name
        proto.sourceVersion = sample.sourceRevision.version ?? ""
        proto.device = sample.device?.name ?? ""
        proto.startTime = Google_Protobuf_Timestamp(date: sample.startDate)
        proto.endTime = Google_Protobuf_Timestamp(date: sample.endDate)
        proto.utcOffsetFromDeviceTimeZone = fromDevice
        proto.utcOffsetSeconds = Int32(zone.secondsFromGMT(for: sample.startDate))
        proto.calendarDate = localCalendarDateString(sample.startDate, timeZone: zone)
        proto.metadataEntries = convertMetadata(sample.metadata)

        switch sample {
        case let quantity as HKQuantitySample:
            guard let canonicalUnit, quantity.quantity.is(compatibleWith: canonicalUnit) else {
                throw HealthKitConversionError.invalidSample
            }
            let numeric = quantity.quantity.doubleValue(for: canonicalUnit)
            guard numeric.isFinite else { throw HealthKitConversionError.invalidSample }
            proto.numericValue = numeric
            proto.rawValue = formatCanonicalNumeric(numeric)
            proto.unit = canonicalUnit.unitString
        case let category as HKCategorySample:
            proto.rawValue = categoryValueName(typeIdentifier: category.categoryType.identifier, value: category.value)
            proto.numericValue = Double(category.value)
        default:
            throw HealthKitConversionError.invalidSample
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

    private static func timeZone(for sample: HKSample) -> (zone: TimeZone, fromDevice: Bool) {
        if let identifier = sample.metadata?[HKMetadataKeyTimeZone] as? String,
           let parsed = TimeZone(identifier: identifier) {
            return (parsed, false)
        }
        return (.current, true)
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
}
#endif
