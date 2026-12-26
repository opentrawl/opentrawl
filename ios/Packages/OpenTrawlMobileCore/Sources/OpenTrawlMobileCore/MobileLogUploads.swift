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
    public static var onChange: (@MainActor (_ shareEvent: Bool) async -> Void)?
    public static var isInBackground = true {
        didSet {
            if isInBackground {
                foreground?.invalidateAndCancel()
                foreground = nil
                cancelRetries()
            }
        }
    }

    private static let appIdentifier = "org.opentrawl.ios.ingest"
    private static let shareIdentifier = "org.opentrawl.ios.share.ingest"
    private static let inExtension = OpenTrawlSharedContainer.inShareExtension
    private static var foreground: URLSession?
    private static var background: URLSession?
    private static var share: URLSession?
    private static var destinations: [MobileIngestSource: Destination] = [:]
    private static var scheduling: Set<Stream> = []
    private static var reschedule: Set<Stream> = []
    private static var retries: [Stream: Task<Void, Never>] = [:]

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

    private static func cancelRetries() {
        for retry in retries.values { retry.cancel() }
        retries.removeAll()
    }

    public static func cancel() {
        cancelRetries()
        destinations.removeAll()
        foreground?.invalidateAndCancel()
        background?.invalidateAndCancel()
        share?.invalidateAndCancel()
        foreground = nil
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
        guard scheduling.insert(stream).inserted else {
            reschedule.insert(stream)
            return
        }
        defer { scheduling.remove(stream) }
        repeat {
            await submitHead(of: stream)
        } while reschedule.remove(stream) != nil
    }

    private static func submitHead(of stream: Stream) async {
        guard let destination = destinations[stream.source] else { return }
        let log = destination.log
        do {
            guard let head = try await log.pendingUpload(
                historical: stream.historical, archive: destination.endpoint.serverBaseURL
            ) else { return }
            let identifier = inExtension ? shareIdentifier : isInBackground ? appIdentifier : nil
            let session = session(identifier: identifier)
            var tasks = await session.allTasks
            if session === foreground, let background { tasks += await background.allTasks }
            guard destinations[stream.source]?.endpoint == destination.endpoint,
                  session === foreground || session === background || session === share else { return }
            do {
                if session === share {
                    guard stream.source == .inbox, let credential = InboxUploadCredential.load(),
                          credential.writerID == head.writerID,
                          credential.archive == destination.endpoint.serverBaseURL,
                          credential.token == destination.endpoint.bearerToken else { return }
                }
                let client = HTTPTrawlClient(configuration: destination.endpoint, session: session)
                let request = try client.mobileUploadRequest(source: stream.source)
                if let active = tasks.first(where: {
                    $0.state != .completed && (try? Upload.read(from: $0))?.stream == stream
                }) {
                    if active.state == .suspended && active.originalRequest?.url == request.url { active.resume() }
                    return
                }
                let upload = Upload(stream: stream, batchIdentifier: head.batchIdentifier)
                let description = try JSONEncoder().encode(upload)
                let task = session.uploadTask(with: request, fromFile: head.fileURL)
                task.taskDescription = String(decoding: description, as: UTF8.self)
                task.priority = stream.historical ? URLSessionTask.lowPriority : URLSessionTask.highPriority
                retries.removeValue(forKey: stream)?.cancel()
                task.resume()
            } catch {
                try await log.failedUpload(error, historical: stream.historical, batchIdentifier: head.batchIdentifier)
                await retryIfTransient(error, stream: stream)
            }
        } catch {
            Logger.mobileUpload.error("Could not start \(stream.source.rawValue, privacy: .public) upload: \(error)")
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
            if stream.source == .inbox { await requestInboxRetry() }
        } else if retries[stream] == nil {
            retries[stream] = Task {
                do { try await Task.sleep(for: .seconds(30)) } catch { return }
                retries[stream] = nil
                await schedule(stream)
            }
        }
    }

    nonisolated static func requestInboxRetry() async {
        #if os(iOS)
        let request = BGProcessingTaskRequest(identifier: "org.opentrawl.ios.sync")
        request.requiresNetworkConnectivity = true
        do {
            if #available(iOS 27, *) {
                try await BGTaskScheduler.shared.submitTaskRequest(request)
            } else {
                try BGTaskScheduler.shared.submit(request)
            }
        } catch {
            Logger.mobileUpload.error("Inbox background retry unavailable: \(error)")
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
            if let foreground { return foreground }
            configuration = .ephemeral
        }
        configuration.urlCache = nil
        configuration.httpCookieStorage = nil
        configuration.httpShouldSetCookies = false
        configuration.urlCredentialStorage = nil
        configuration.httpMaximumConnectionsPerHost = 4
        configuration.timeoutIntervalForResource = 300
        let session = URLSession(configuration: configuration, delegate: UploadDelegate(), delegateQueue: .main)
        switch identifier {
        case shareIdentifier: share = session
        case appIdentifier: background = session
        default: foreground = session
        }
        return session
    }

    fileprivate static func completed(_ task: URLSessionTask, data: Data, error: Error?, session: URLSession) async {
        do {
            let upload = try Upload.read(from: task)
            let stream = upload.stream
            guard session === foreground || session === background || session === share else { return }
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
                        if inExtension { await requestInboxRetry() }
                    default:
                        break
                    }
                }
                await retryIfTransient(error, stream: stream)
                throw error
            }
            guard session === foreground || session === background || session === share else { return }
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
