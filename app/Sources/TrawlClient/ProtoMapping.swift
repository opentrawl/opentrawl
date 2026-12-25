import Foundation

func isNonBlank(_ value: String) -> Bool {
  !value.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
}

func isValidAnchorIdentifier(_ anchor: RecordAnchorIdentifier) -> Bool {
  let value = anchor.recordAnchorIdentifier
  guard !value.isEmpty, value.utf8.count <= 128 else { return false }
  return value.utf8.allSatisfy {
    ($0 >= 65 && $0 <= 90) || ($0 >= 97 && $0 <= 122) || ($0 >= 48 && $0 <= 57)
      || $0 == 45 || $0 == 46 || $0 == 95
  }
}

func isValidSemanticKind(_ value: String) -> Bool {
  guard !value.isEmpty else { return false }
  return value.utf8.allSatisfy {
    ($0 >= 97 && $0 <= 122) || ($0 >= 48 && $0 <= 57) || $0 == 95
  }
}

extension Trawl_App_TrawlerArchiveUpdateProgress {
  func decodedTrawlerArchiveUpdateProgress() throws -> TrawlerArchiveUpdateProgress {
    let updatingTrawler = updatingTrawler.decodedRegisteredTrawlerIdentity
    guard !updatingTrawler.registeredTrawlerIdentity.isEmpty else {
      throw TrawlClientError.invalidProtobuf
    }
    switch phase {
    case .building:
      return .building(updatingTrawler: updatingTrawler)
    case .finalising:
      return .finalising(updatingTrawler: updatingTrawler)
    case .unspecified, .UNRECOGNIZED:
      throw TrawlClientError.invalidProtobuf
    }
  }
}
