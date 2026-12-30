#if os(iOS)
import BackgroundTasks
#endif
import Foundation
import OSLog
import TrawlClient

/// The app and its extension must never own the same background session at
/// the same time. Only reconnect to the extension's session on an iOS wake.
@MainActor
public enum MobileLogUploads {
    public nonisolated static let retryIdentifier = "org.opentrawl.ios.upload"
    public typealias EndUploadTime = @MainActor () -> Void
    public static var beginUploadTime: (@MainActor (_ expire: @escaping @MainActor () -> Void) -> EndUploadTime?)?
    public static var onChange: (@MainActor (_ shareEvent: Bool) async -> Void)?
    public static var onDiagnostic: (@MainActor (_ category: String, _ message: String) -> Void)?
    public static var isInBackground = true {
        didSet {
            if !isInBackground {
                resumeDeferredUploads()
            } else {
                cancelRetries()
                foregroundStreams.removeAll()
                for (stream, upload) in directUploads where upload.end == nil {
                    upload.task.cancel()
                    directUploads.removeValue(forKey: stream)
                }
            }
        }
    }

    private static let appIdentifier = "org.opentrawl.ios.ingest"
    private static let shareIdentifier = "org.opentrawl.ios.share.ingest"
    private static let maximumBackgroundDirectHealthUploadBytes = 4 * 1024 * 1024
    private static let inExtension = OpenTrawlSharedContainer.inShareExtension
    private static var direct: URLSession?
    private static var background: URLSession?
    private static var share: URLSession?
    private static var destinations: [MobileIngestSource: Destination] = [:]
    private static var foregroundStreams: Set<Stream> = []
    // A scheduled processing task must hand files to iOS before reporting
    // completion. Live callbacks can instead deliver small batches directly.
    @TaskLocal public static var requiresSystemTransfer = false

    private struct BackgroundRetry {
        let delay: Duration
        let earliestAttempt: ContinuousClock.Instant
    }
    private static var backgroundRetries: [Stream: BackgroundRetry] = [:]

    private static var directUploads: [Stream: DirectUpload] = [:]
    private static var scheduling: Set<Submission> = []
    private static var reschedule: Set<Submission> = []
    private static var retries: [Stream: Task<Void, Never>] = [:]

    private struct DirectUpload {
        let task: URLSessionUploadTask
        let end: EndUploadTime?
    }

    private struct Submission: Hashable {
        let stream: Stream
        let inBackground: Bool
    }

    private struct Destination {
        let log: MobileIngestLog
        let endpoint: RemoteArchiveEndpointConfiguration
    }

    fileprivate struct Stream: Hashable, Codable {
        let source: MobileIngestSource
        let historical: Bool
    }

    fileprivate struct Upload: Codable {
        let stream: Stream
        let batchIdentifier: String

        static func read(from task: URLSessionTask) throws -> Upload {
            guard let description = task.taskDescription else { throw TrawlClientError.invalidFrame }
            return try JSONDecoder().decode(Upload.self, from: Data(description.utf8))
        }
    }

    public static func handleEvents(for identifier: String, completionHandler: @escaping () -> Void) {
        guard identifier == appIdentifier || identifier == shareIdentifier else {
            completionHandler()
            return
        }
        let session = session(identifier: identifier)
        guard let delegate = session.delegate as? UploadDelegate else {
            completionHandler()
            return
        }
        delegate.completion = completionHandler
    }

    // A new route or explicit sync can try immediately. Otherwise retry on
    // a later source wake, without a timer or dependence on BGTaskScheduler.
    static func resumeDeferredUploads() {
        backgroundRetries.removeAll()
        cancelRetries()
    }

    private static func cancelRetries() {
        for retry in retries.values { retry.cancel() }
        retries.removeAll()
    }

    public static func cancel() {
        cancelRetries()
        destinations.removeAll()
        backgroundRetries.removeAll()
        foregroundStreams.removeAll()
        for upload in directUploads.values { upload.end?() }
        directUploads.removeAll()
        direct?.invalidateAndCancel()
        background?.invalidateAndCancel()
        share?.invalidateAndCancel()
        direct = nil
        background = nil
        share = nil
    }

    static func start(_ log: MobileIngestLog, endpoint: RemoteArchiveEndpointConfiguration) async {
        guard !inExtension || log.source == .inbox else { return }
        destinations[log.source] = Destination(log: log, endpoint: endpoint)
        await schedule(Stream(source: log.source, historical: false))
        if log.source == .health {
            await schedule(Stream(source: .health, historical: true))
        }
    }

    private static func schedule(_ stream: Stream) async {
        // A foreground takeover must not queue behind a query to the
        // background transfer daemon, even on a cold session reconnect.
        let submission = Submission(stream: stream, inBackground: isInBackground)
        guard scheduling.insert(submission).inserted else {
            reschedule.insert(submission)
            return
        }
        defer { scheduling.remove(submission) }
        repeat {
            await submitHead(submission)
        } while reschedule.remove(submission) != nil
    }

    private static func submitHead(_ submission: Submission) async {
        let stream = submission.stream
        if let retry = backgroundRetries[stream], ContinuousClock.now < retry.earliestAttempt { return }
        guard directUploads[stream] == nil, retries[stream] == nil,
              let destination = destinations[stream.source] else { return }
        let log = destination.log
        do {
            guard let head = try await log.pendingUpload(
                historical: stream.historical, archive: destination.endpoint.serverBaseURL
            ), destinations[stream.source]?.endpoint == destination.endpoint,
               submission.inBackground == isInBackground, directUploads[stream] == nil else { return }
            do {
                let upload = Upload(stream: stream, batchIdentifier: head.batchIdentifier)
                let description = String(decoding: try JSONEncoder().encode(upload), as: UTF8.self)
                if !inExtension && !isInBackground {
                    let foreground = session(identifier: nil)
                    let request = try HTTPTrawlClient(configuration: destination.endpoint, session: foreground)
                        .mobileUploadRequest(source: stream.source)
                    let task = uploadTask(foreground, request: request, file: head.fileURL, description: description, stream: stream)
                    directUploads[stream] = DirectUpload(task: task, end: nil)
                    task.resume()
                    if foregroundStreams.insert(stream).inserted { takeOverBackgroundUpload(stream) }
                    return
                }
                let session = session(identifier: inExtension ? shareIdentifier : appIdentifier)
                let tasks = await session.allTasks
                guard destinations[stream.source]?.endpoint == destination.endpoint,
                      session === background || session === share, directUploads[stream] == nil,
                      isInBackground || inExtension else { return }
                if inExtension {
                    guard stream.source == .inbox, let credential = InboxUploadCredential.load(),
                          credential.writerID == head.writerID,
                          credential.archive == destination.endpoint.serverBaseURL,
                          credential.token == destination.endpoint.bearerToken else { return }
                }
                let request = try HTTPTrawlClient(configuration: destination.endpoint, session: session)
                    .mobileUploadRequest(source: stream.source)
                for task in tasks where task.state == .running || task.state == .suspended {
                    guard let prior = try? Upload.read(from: task), prior.stream == stream,
                          prior.batchIdentifier == head.batchIdentifier, task.originalRequest?.url == request.url else { continue }
                    if task.state == .suspended { task.resume() }
                    return
                }
                let directEligibility = backgroundDirectUploadEligibility(stream: stream, fileURL: head.fileURL)
                if !requiresSystemTransfer, !inExtension, case .allowed = directEligibility,
                   startDirectUpload(stream, head: head, description: description, daemon: session, request: request) {
                    return
                }
                if isInBackground, !inExtension {
                    let reason: String? = switch directEligibility {
                    case .allowed:
                        requiresSystemTransfer ? "scheduled-task" : "no-bg-time"
                    case .deferredToBackgroundSession(let diagnosticReason):
                        requiresSystemTransfer ? (diagnosticReason == nil ? nil : "scheduled-task") : diagnosticReason
                    }
                    if let reason {
                        onDiagnostic?(
                            stream.source.rawValue,
                            "queued background transfer seq=\(head.sequenceNumber) historical=\(stream.historical) reason=\(reason)"
                        )
                    }
                }
                uploadTask(session, request: request, file: head.fileURL, description: description, stream: stream).resume()
            } catch {
                try await log.failedUpload(error, historical: stream.historical, batchIdentifier: head.batchIdentifier)
                await retryIfTransient(error, stream: stream)
            }
        } catch {
            Logger.mobileUpload.error("Could not start \(stream.source.rawValue, privacy: .public) upload: \(error)")
        }
    }

    private enum BackgroundDirectUploadEligibility {
        case allowed
        case deferredToBackgroundSession(diagnosticReason: String?)
    }

    private static func backgroundDirectUploadEligibility(
        stream: Stream,
        fileURL: URL
    ) -> BackgroundDirectUploadEligibility {
        switch stream.source {
        case .location, .reminders:
            return .allowed
        case .health:
            guard let size = (try? fileURL.resourceValues(forKeys: [.fileSizeKey]))?.fileSize else {
                return .deferredToBackgroundSession(diagnosticReason: "unreadable-file")
            }
            return size <= maximumBackgroundDirectHealthUploadBytes
                ? .allowed
                : .deferredToBackgroundSession(diagnosticReason: "large-file")
        case .inbox:
            return .deferredToBackgroundSession(diagnosticReason: nil)
        }
    }

    // Called only after checking daemon ownership of this exact file.
    // Expiration must submit the immutable head before UIKit ends our time.
    private static func startDirectUpload(
        _ stream: Stream, head: PendingMobileUpload, description: String, daemon: URLSession, request: URLRequest
    ) -> Bool {
        var directRequest = request
        directRequest.timeoutInterval = stream.source == .health ? 15 : 8
        let task = uploadTask(session(identifier: nil), request: directRequest, file: head.fileURL,
                              description: description, stream: stream)
        guard let end = beginUploadTime?({
            guard directUploads[stream]?.task === task, task.state == .running else { return }
            directUploads.removeValue(forKey: stream)
            task.cancel()
            onDiagnostic?(
                stream.source.rawValue,
                "handed off upload seq=\(head.sequenceNumber) historical=\(stream.historical) to background session on expiration"
            )
            uploadTask(daemon, request: request, file: head.fileURL, description: description, stream: stream).resume()
        }) else {
            task.cancel()
            return false
        }
        directUploads[stream] = DirectUpload(task: task, end: end)
        task.resume()
        return true
    }

    private static func uploadTask(
        _ session: URLSession, request: URLRequest, file: URL, description: String, stream: Stream
    ) -> URLSessionUploadTask {
        let task = session.uploadTask(with: request, fromFile: file)
        task.taskDescription = description
        task.priority = stream.historical ? URLSessionTask.lowPriority : URLSessionTask.highPriority
        retries.removeValue(forKey: stream)?.cancel()
        return task
    }

    // Only retire a daemon transfer once the app has dispatched its
    // replacement. Never wait for the daemon on the direct upload path.
    private static func takeOverBackgroundUpload(_ stream: Stream) {
        let session = session(identifier: appIdentifier)
        Task {
            let tasks = await session.allTasks
            guard session === background, !isInBackground else { return }
            for task in tasks where task.state == .running || task.state == .suspended {
                guard task.response == nil,
                      let upload = try? Upload.read(from: task), upload.stream == stream else { continue }
                task.cancel()
            }
        }
    }

    // A Mac can sleep and return without the phone's network path changing.
    private static func retryIfTransient(_ error: Error, stream: Stream) async {
        switch error {
        case is URLError, TrawlClientError.remoteServerUnreachable, TrawlClientError.timedOut,
             TrawlClientError.remoteInsecureTransportRejected:
            break
        default:
            return
        }
        if isInBackground || inExtension {
            if !inExtension {
                let delay = min((backgroundRetries[stream]?.delay ?? .seconds(15)) * 2, .seconds(300))
                backgroundRetries[stream] = BackgroundRetry(delay: delay, earliestAttempt: .now + delay)
            }
            await requestBackgroundRetry()
        } else if retries[stream] == nil {
            retries[stream] = Task {
                do { try await Task.sleep(for: .seconds(30)) } catch { return }
                retries[stream] = nil
                await schedule(stream)
            }
        }
    }

    nonisolated static func requestBackgroundRetry() async {
        #if os(iOS)
        let request = BGProcessingTaskRequest(identifier: retryIdentifier)
        request.requiresNetworkConnectivity = true
        do {
            if #available(iOS 27, *) {
                try await BGTaskScheduler.shared.submitTaskRequest(request)
            } else {
                try BGTaskScheduler.shared.submit(request)
            }
        } catch {
            Logger.mobileUpload.error("Background upload retry unavailable: \(error)")
        }
        #endif
    }

    private static func session(identifier: String?) -> URLSession {
        let configuration: URLSessionConfiguration
        switch identifier {
        case shareIdentifier:
            if let share { return share }
            configuration = .background(withIdentifier: shareIdentifier)
            configuration.sharedContainerIdentifier = OpenTrawlSharedContainer.appGroupIdentifier
        case appIdentifier:
            if let background { return background }
            configuration = .background(withIdentifier: appIdentifier)
        default:
            if let direct { return direct }
            configuration = .ephemeral
            configuration.timeoutIntervalForResource = 300
        }
        configuration.urlCache = nil
        configuration.httpCookieStorage = nil
        configuration.httpShouldSetCookies = false
        configuration.urlCredentialStorage = nil
        configuration.httpMaximumConnectionsPerHost = 4
        let session = URLSession(configuration: configuration, delegate: UploadDelegate(), delegateQueue: .main)
        switch identifier {
        case shareIdentifier: share = session
        case appIdentifier: background = session
        default: direct = session
        }
        return session
    }

    fileprivate static func completed(_ task: URLSessionTask, data: Data, error: Error?, session: URLSession) async {
        // Release the execution assertion even if a callback cannot be
        // decoded. Keep it through the receipt commit and next handoff.
        let active = directUploads.first { $0.value.task === task }
        if let active { directUploads.removeValue(forKey: active.key) }
        defer { active?.value.end?() }
        do {
            let upload = try Upload.read(from: task)
            let stream = upload.stream
            guard session === direct || session === background || session === share else { return }
            if session === share && stream.source != .inbox { throw TrawlClientError.invalidFrame }
            let destination = destinations[stream.source]
            let log = destination?.log ?? MobileIngestLog(source: stream.source)
            if let error = error as? URLError, error.code == .cancelled { return }
            do {
                try await log.finish(upload, data: data, response: task.response, error: error)
            } catch {
                if session === share, let failure = error as? TrawlClientError {
                    switch failure {
                    case .remoteAuthenticationRequired, .remoteAccessDenied:
                        let sent = task.originalRequest?.value(forHTTPHeaderField: "Authorization")
                        if let current = InboxUploadCredential.load(),
                           sent == nil || sent == "Bearer \(current.token)" {
                            InboxUploadCredential.clear()
                        }
                        if inExtension { await requestBackgroundRetry() }
                    default:
                        break
                    }
                }
                await retryIfTransient(error, stream: stream)
                let mode = session === direct ? "direct" : (session === share ? "share" : "background")
                let nsError = error as NSError
                onDiagnostic?(
                    stream.source.rawValue,
                    "upload failed mode=\(mode) historical=\(stream.historical) error=\(nsError.domain)#\(nsError.code)"
                )
                throw error
            }
            guard session === direct || session === background || session === share else { return }
            backgroundRetries.removeValue(forKey: stream)
            // On a cold Share Sheet wake the app owns the next upload. Never
            // construct a request with the app token on the extension session.
            if session === share && !inExtension {
                await onChange?(true)
                return
            }
            if session !== share, destinations[stream.source] == nil,
               let paired = OpenTrawlSharedContainer.appEndpoint(),
               let request = try? HTTPTrawlClient(configuration: paired, session: session).mobileUploadRequest(source: stream.source),
               request.url == task.originalRequest?.url {
                destinations[stream.source] = Destination(log: log, endpoint: paired)
            }
            await schedule(stream)
        } catch {
            Logger.mobileUpload.error("Mobile upload paused: \(error)")
        }
        await onChange?(session === share)
    }

    fileprivate static func finishedEvents(_ session: URLSession) {
        if session === share && !inExtension {
            share = nil
            session.finishTasksAndInvalidate()
        }
    }
}

extension Logger {
    static let mobileUpload = Logger(subsystem: "org.opentrawl.ios", category: "ingest")
}

private extension MobileIngestLog {
    func failedUpload(_ error: Error, historical: Bool, batchIdentifier: String) async throws {
        try recordFailure(error, historical: historical, batchIdentifier: batchIdentifier)
    }

    func finish(
        _ upload: MobileLogUploads.Upload, data: Data, response: URLResponse?, error: Error?
    ) async throws {
        do {
            if let error { throw error }
            let receipt = try HTTPTrawlClient.mobileReceipt(
                for: source, batchIdentifier: upload.batchIdentifier, data: data, response: response
            )
            try acknowledge(historical: upload.stream.historical, receipt: receipt)
        } catch {
            try recordFailure(error, historical: upload.stream.historical, batchIdentifier: upload.batchIdentifier)
            throw error
        }
    }
}

// URLSession delivers these callbacks on OperationQueue.main. iOS must not
// suspend the app until the receipt has committed and the next file is handed off.
@MainActor
private final class UploadDelegate: NSObject, URLSessionDataDelegate {
    var completion: (() -> Void)?
    private var responses: [Int: Data] = [:]
    private var pendingCompletions = 0
    private var eventsFinished = false
    private static let responseLimit = 64 * 1024

    nonisolated func urlSession(
        _ session: URLSession, task: URLSessionTask,
        willPerformHTTPRedirection response: HTTPURLResponse,
        newRequest request: URLRequest, completionHandler: @escaping @Sendable (URLRequest?) -> Void
    ) {
        completionHandler(nil)
    }

    nonisolated func urlSession(_ session: URLSession, dataTask: URLSessionDataTask, didReceive data: Data) {
        MainActor.assumeIsolated {
            let key = dataTask.taskIdentifier
            let space = Self.responseLimit + 1 - (responses[key]?.count ?? 0)
            responses[key, default: Data()].append(data.prefix(space))
        }
    }

    nonisolated func urlSession(_ session: URLSession, task: URLSessionTask, didCompleteWithError error: Error?) {
        MainActor.assumeIsolated {
            let data = responses.removeValue(forKey: task.taskIdentifier) ?? Data()
            pendingCompletions += 1
            Task {
                let failure = data.count > Self.responseLimit ? TrawlClientError.oversizedFrame : error
                await MobileLogUploads.completed(task, data: data, error: failure, session: session)
                pendingCompletions -= 1
                completeIfReady(session)
            }
        }
    }

    nonisolated func urlSessionDidFinishEvents(forBackgroundURLSession session: URLSession) {
        MainActor.assumeIsolated {
            eventsFinished = true
            completeIfReady(session)
        }
    }

    private func completeIfReady(_ session: URLSession) {
        guard eventsFinished, pendingCompletions == 0 else { return }
        eventsFinished = false
        MobileLogUploads.finishedEvents(session)
        let handler = completion
        completion = nil
        handler?()
    }
}
