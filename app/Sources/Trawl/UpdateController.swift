import Foundation
import OSLog
import Sparkle
import SwiftUI

@MainActor
final class UpdateController: NSObject, SPUUpdaterDelegate {
  private var controller: SPUStandardUpdaterController!
  private let archiveRefreshIsRunning: () -> Bool
  private let managedHelperProcessIdentifiers: () -> Set<pid_t>
  private let logger = Logger(subsystem: "org.opentrawl.trawl", category: "SoftwareUpdates")
  private var pendingInstallation: Task<Void, Never>?
  let isConfigured: Bool

  init(
    bundle: Bundle = .main,
    archiveRefreshIsRunning: @escaping () -> Bool = { false },
    managedHelperProcessIdentifiers: @escaping () -> Set<pid_t> = { [] }
  ) {
    self.archiveRefreshIsRunning = archiveRefreshIsRunning
    self.managedHelperProcessIdentifiers = managedHelperProcessIdentifiers
    isConfigured =
      bundle.object(forInfoDictionaryKey: "SUFeedURL") != nil
      && bundle.object(forInfoDictionaryKey: "SUPublicEDKey") != nil
    super.init()
    controller = SPUStandardUpdaterController(
      startingUpdater: isConfigured,
      updaterDelegate: self,
      userDriverDelegate: nil
    )
    if isConfigured, controller.updater.automaticallyChecksForUpdates {
      controller.updater.checkForUpdatesInBackground()
    }
  }

  func updater(
    _ updater: SPUUpdater,
    willInstallUpdateOnQuit item: SUAppcastItem,
    immediateInstallationBlock install: @escaping () -> Void
  ) -> Bool {
    logger.notice("Software update downloaded; waiting for CLI and archive refresh to finish")
    pendingInstallation = Task { @MainActor in
      while !Task.isCancelled {
        if !archiveRefreshIsRunning(), cliIsIdle() {
          logger.notice("Installing software update and relaunching")
          UserDefaults.standard.set(true, forKey: "OpenTrawlLaunchInBackground")
          install()
          return
        }
        try? await Task.sleep(for: .seconds(2))
      }
    }
    return true
  }

  private func cliIsIdle() -> Bool {
    let process = Process()
    process.executableURL = URL(fileURLWithPath: "/usr/bin/pgrep")
    process.arguments = [
      "-u", String(getuid()), "-f",
      "^([^\n]*/)?(trawl|Trawl (--cli|__trawlkit_wire))( |$)",
    ]
    let outputPipe = Pipe()
    process.standardOutput = outputPipe
    process.standardError = FileHandle.nullDevice
    do {
      try process.run()
      let outputData = outputPipe.fileHandleForReading.readDataToEndOfFile()
      process.waitUntilExit()
      if process.terminationStatus == 1 {
        return true
      }
      guard process.terminationStatus == 0 else {
        logger.error("CLI activity check failed with exit status \(process.terminationStatus)")
        return false
      }
      let ignoredIdentifiers = managedHelperProcessIdentifiers()
      guard
        let otherActiveCLIIdentifiers = Self.otherActiveCLIProcessIdentifiers(
          fromPgrepOutput: outputData,
          excludingManagedHelperProcessIdentifiers: ignoredIdentifiers
        )
      else {
        logger.error("Cannot parse CLI activity check output")
        return false
      }
      return otherActiveCLIIdentifiers.isEmpty
    } catch {
      logger.error("Cannot check CLI activity: \(error.localizedDescription, privacy: .public)")
      return false
    }
  }

  nonisolated static func otherActiveCLIProcessIdentifiers(
    fromPgrepOutput outputData: Data,
    excludingManagedHelperProcessIdentifiers managedIdentifiers: Set<pid_t>
  ) -> Set<pid_t>? {
    guard let outputText = String(data: outputData, encoding: .utf8) else {
      return nil
    }
    var remainingIdentifiers = Set<pid_t>()
    for rawLine in outputText.split(whereSeparator: \.isNewline) {
      let trimmed = rawLine.trimmingCharacters(in: .whitespacesAndNewlines)
      guard !trimmed.isEmpty else { continue }
      guard let processIdentifier = pid_t(trimmed), processIdentifier > 0 else {
        return nil
      }
      if !managedIdentifiers.contains(processIdentifier) {
        remainingIdentifiers.insert(processIdentifier)
      }
    }
    return remainingIdentifiers
  }

  func updater(_ updater: SPUUpdater, didAbortWithError error: Error) {
    logger.error("Software update failed: \(error.localizedDescription, privacy: .public)")
  }

  func checkForUpdates() {
    controller.checkForUpdates(nil)
  }
}

struct CheckForUpdatesCommand: View {
  let updates: UpdateController

  var body: some View {
    Button("Check for Updates…") {
      updates.checkForUpdates()
    }
    .disabled(!updates.isConfigured)
  }
}
