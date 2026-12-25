#if os(macOS)
import Darwin
import Foundation
import OSLog
import SwiftProtobuf

/// Listens on `<stateRoot>/photo-fetch.sock` (mode `0600`, verified same-UID)
/// while `OpenTrawl.app` runs in local archive mode so local CLI, SSH, and
/// stdio MCP processes can fetch uncached Apple Photos through `OpenTrawl.app`'s
/// own macOS Photos permission without private Apple APIs.
public final class LocalOpenTrawlAppPhotoFetchServer: @unchecked Sendable {
  public static let socketFileName = "photo-fetch.sock"

  private static let logger = Logger(subsystem: "org.opentrawl.trawl", category: "photo-fetch-socket")
  private static let maximumRequestFrameBytes = 64 * 1024
  private static let socketReadTimeoutSeconds: Int = 5

  private let runtimeConfiguration: TrawlRuntimeConfiguration
  private let processClient: ProcessTrawlClient
  private let acceptQueue = DispatchQueue(label: "org.opentrawl.trawl.local-photo-fetch-socket")
  private let stateLock = NSLock()

  private var listenFD: Int32 = -1
  private var acceptSource: DispatchSourceRead?
  private var boundSocketPath: String?
  private var activeTasks: [UUID: Task<Void, Never>] = [:]

  public init(runtimeConfiguration: TrawlRuntimeConfiguration) {
    self.runtimeConfiguration = runtimeConfiguration
    self.processClient = ProcessTrawlClient(configuration: runtimeConfiguration)
  }

  deinit {
    stop()
  }

  public var socketPath: String {
    Self.resolveStateRootURL(stateRoot: runtimeConfiguration.stateRoot)
      .appending(path: Self.socketFileName, directoryHint: .notDirectory)
      .path
  }

  public func start() {
    stateLock.lock()
    if listenFD >= 0 {
      stateLock.unlock()
      return
    }
    let path = socketPath
    do {
      let fd = try Self.bindUnixSocket(at: path)
      let source = DispatchSource.makeReadSource(fileDescriptor: fd, queue: acceptQueue)
      source.setEventHandler { [weak self] in
        self?.acceptPendingConnections(listenFD: fd)
      }
      source.setCancelHandler {
        Darwin.close(fd)
      }
      listenFD = fd
      acceptSource = source
      boundSocketPath = path
      stateLock.unlock()
      source.resume()
    } catch {
      stateLock.unlock()
      Self.logger.error("Failed to start local photo-fetch socket: \(error.localizedDescription, privacy: .public)")
    }
  }

  public func stop() {
    stateLock.lock()
    let source = acceptSource
    let fd = listenFD
    let path = boundSocketPath
    let tasksToCancel = Array(activeTasks.values)
    acceptSource = nil
    listenFD = -1
    boundSocketPath = nil
    activeTasks.removeAll()
    stateLock.unlock()

    for task in tasksToCancel {
      task.cancel()
    }
    if let source {
      source.cancel()
    } else if fd >= 0 {
      Darwin.close(fd)
    }
    if let path {
      Darwin.unlink(path)
    }
  }

  private func acceptPendingConnections(listenFD: Int32) {
    while true {
      let clientFD = Darwin.accept(listenFD, nil, nil)
      if clientFD < 0 {
        if errno == EAGAIN || errno == EWOULDBLOCK || errno == EINTR {
          return
        }
        return
      }
      var peerUID: uid_t = 0
      var peerGID: gid_t = 0
      guard Darwin.getpeereid(clientFD, &peerUID, &peerGID) == 0, peerUID == Darwin.getuid() else {
        Darwin.close(clientFD)
        continue
      }
      // On macOS, accept() inherits O_NONBLOCK from listenFD; clear it so
      // blocking reads honour SO_RCVTIMEO instead of failing with EAGAIN.
      let clientFlags = Darwin.fcntl(clientFD, F_GETFL, 0)
      if clientFlags >= 0 {
        _ = Darwin.fcntl(clientFD, F_SETFL, clientFlags & ~O_NONBLOCK)
      }
      var noSigPipe: Int32 = 1
      _ = Darwin.setsockopt(
        clientFD,
        SOL_SOCKET,
        SO_NOSIGPIPE,
        &noSigPipe,
        socklen_t(MemoryLayout<Int32>.size)
      )
      var timeout = timeval(tv_sec: Self.socketReadTimeoutSeconds, tv_usec: 0)
      _ = Darwin.setsockopt(
        clientFD,
        SOL_SOCKET,
        SO_RCVTIMEO,
        &timeout,
        socklen_t(MemoryLayout<timeval>.size)
      )

      let taskID = UUID()
      let task = Task.detached(priority: .userInitiated) { [weak self] in
        defer {
          Darwin.close(clientFD)
          self?.finishTask(taskID)
        }
        guard let self else { return }
        await self.handleClient(fd: clientFD)
      }
      stateLock.lock()
      activeTasks[taskID] = task
      stateLock.unlock()
    }
  }

  private func finishTask(_ taskID: UUID) {
    stateLock.lock()
    activeTasks.removeValue(forKey: taskID)
    stateLock.unlock()
  }

  private func handleClient(fd: Int32) async {
    let request: Trawl_Photo_LocalOpenTrawlAppPhotoFetchRequest
    do {
      request = try Self.readDelimitedMessage(
        from: fd,
        as: Trawl_Photo_LocalOpenTrawlAppPhotoFetchRequest.self
      )
    } catch {
      return
    }

    let uuid = request.applePhotoUuid.trimmingCharacters(in: .whitespacesAndNewlines).uppercased()
    guard Self.isValidApplePhotoUUID(uuid) else {
      var response = Trawl_Photo_LocalOpenTrawlAppPhotoFetchResponse()
      response.fetchFailureMessage = "Photo identifier is not a valid Apple Photo UUID."
      try? Self.writeDelimitedMessage(response, to: fd)
      return
    }

    let response: Trawl_Photo_LocalOpenTrawlAppPhotoFetchResponse
    do {
      response = try await processClient.fetchPhotoForLocalOpenTrawlApp(applePhotoUUID: uuid)
    } catch is CancellationError {
      var failed = Trawl_Photo_LocalOpenTrawlAppPhotoFetchResponse()
      failed.fetchFailureMessage = "Fetching the picture was cancelled."
      response = failed
    } catch {
      var failed = Trawl_Photo_LocalOpenTrawlAppPhotoFetchResponse()
      failed.fetchFailureMessage = "OpenTrawl.app could not fetch this photo."
      response = failed
    }
    try? Self.writeDelimitedMessage(response, to: fd)
  }

  private static func isValidApplePhotoUUID(_ candidate: String) -> Bool {
    candidate.count == 36 && UUID(uuidString: candidate) != nil
  }

  private static func resolveStateRootURL(stateRoot: String?) -> URL {
    if let explicit = stateRoot?.trimmingCharacters(in: .whitespacesAndNewlines), !explicit.isEmpty {
      return URL(filePath: (explicit as NSString).expandingTildeInPath, directoryHint: .isDirectory)
    }
    return FileManager.default.homeDirectoryForCurrentUser
      .appending(path: ".opentrawl", directoryHint: .isDirectory)
  }

  private static func bindUnixSocket(at path: String) throws -> Int32 {
    let parentURL = URL(filePath: path).deletingLastPathComponent()
    try FileManager.default.createDirectory(
      at: parentURL,
      withIntermediateDirectories: true,
      attributes: [.posixPermissions: 0o700]
    )
    Darwin.unlink(path)

    let fd = Darwin.socket(AF_UNIX, SOCK_STREAM, 0)
    guard fd >= 0 else {
      throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
    }

    var addr = sockaddr_un()
    addr.sun_family = sa_family_t(AF_UNIX)
    let pathBytes = Array(path.utf8)
    guard pathBytes.count < MemoryLayout.size(ofValue: addr.sun_path) else {
      Darwin.close(fd)
      throw NSError(domain: NSPOSIXErrorDomain, code: Int(ENAMETOOLONG))
    }
    withUnsafeMutableBytes(of: &addr.sun_path) { raw in
      raw.copyBytes(from: pathBytes)
    }

    let bindResult = withUnsafePointer(to: &addr) { pointer in
      pointer.withMemoryRebound(to: sockaddr.self, capacity: 1) { sockAddr in
        Darwin.bind(fd, sockAddr, socklen_t(MemoryLayout<sockaddr_un>.size))
      }
    }
    guard bindResult == 0 else {
      let code = Int(errno)
      Darwin.close(fd)
      throw NSError(domain: NSPOSIXErrorDomain, code: code)
    }

    _ = Darwin.chmod(path, 0o600)

    let flags = Darwin.fcntl(fd, F_GETFL, 0)
    if flags >= 0 {
      _ = Darwin.fcntl(fd, F_SETFL, flags | O_NONBLOCK)
    }

    guard Darwin.listen(fd, 16) == 0 else {
      let code = Int(errno)
      Darwin.close(fd)
      Darwin.unlink(path)
      throw NSError(domain: NSPOSIXErrorDomain, code: code)
    }
    return fd
  }

  private static func readDelimitedMessage<M: SwiftProtobuf.Message>(
    from fd: Int32,
    as type: M.Type
  ) throws -> M {
    let length = try readVarint(from: fd)
    guard length > 0, length <= maximumRequestFrameBytes else {
      throw TrawlClientError.invalidFrame
    }
    let payload = try readExactBytes(count: length, from: fd)
    return try M(serializedBytes: payload)
  }

  private static func writeDelimitedMessage<M: SwiftProtobuf.Message>(
    _ message: M,
    to fd: Int32
  ) throws {
    let payload = try message.serializedData()
    guard !payload.isEmpty else { return }
    var framed = encodeVarint(UInt64(payload.count))
    framed.append(payload)
    try writeAllBytes(framed, to: fd)
  }

  private static func readVarint(from fd: Int32) throws -> Int {
    var result: UInt64 = 0
    var shift: UInt64 = 0
    var byte: UInt8 = 0
    while shift < 64 {
      let n = Darwin.read(fd, &byte, 1)
      if n == 0 { throw TrawlClientError.invalidFrame }
      if n < 0 {
        if errno == EINTR { continue }
        throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
      }
      result |= UInt64(byte & 0x7F) << shift
      if (byte & 0x80) == 0 {
        return Int(result)
      }
      shift += 7
    }
    throw TrawlClientError.invalidFrame
  }

  private static func encodeVarint(_ value: UInt64) -> Data {
    var remaining = value
    var output = Data()
    while true {
      var byte = UInt8(remaining & 0x7F)
      remaining >>= 7
      if remaining != 0 {
        byte |= 0x80
        output.append(byte)
      } else {
        output.append(byte)
        break
      }
    }
    return output
  }

  private static func readExactBytes(count: Int, from fd: Int32) throws -> Data {
    var buffer = [UInt8](repeating: 0, count: count)
    var offset = 0
    while offset < count {
      let n = buffer.withUnsafeMutableBytes { raw -> Int in
        guard let base = raw.baseAddress else { return -1 }
        return Darwin.read(fd, base.advanced(by: offset), count - offset)
      }
      if n == 0 { throw TrawlClientError.invalidFrame }
      if n < 0 {
        if errno == EINTR { continue }
        throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
      }
      offset += n
    }
    return Data(buffer)
  }

  private static func writeAllBytes(_ data: Data, to fd: Int32) throws {
    var offset = 0
    let total = data.count
    while offset < total {
      let n = data.withUnsafeBytes { raw -> Int in
        guard let base = raw.baseAddress else { return -1 }
        return Darwin.write(fd, base.advanced(by: offset), total - offset)
      }
      if n < 0 {
        if errno == EINTR { continue }
        throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno))
      }
      offset += n
    }
  }
}

#endif
