import Darwin
import Foundation

public enum FullDiskAccessStatus: Sendable, Equatable {
  case granted
  case denied
  case undetermined
}

/// macOS has no API that reports Full Disk Access, so this tries to open files
/// that only an app with that access can open. The first one that exists
/// decides. Without any of them the answer stays undetermined.
public func currentFullDiskAccessStatus() -> FullDiskAccessStatus {
  let pathsBehindFullDiskAccess = [
    "~/Library/Messages/chat.db",
    "~/Library/Group Containers/group.net.whatsapp.WhatsApp.shared/ChatStorage.sqlite",
    "~/Library/Group Containers/group.com.apple.notes/NoteStore.sqlite",
  ]
  for path in pathsBehindFullDiskAccess {
    let descriptor = Darwin.open((path as NSString).expandingTildeInPath, O_RDONLY | O_CLOEXEC)
    if descriptor >= 0 {
      _ = Darwin.close(descriptor)
      return .granted
    }
    if errno == EACCES || errno == EPERM {
      return .denied
    }
  }
  return .undetermined
}
