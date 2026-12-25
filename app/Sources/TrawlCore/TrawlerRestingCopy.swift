import TrawlClient

public struct RestingTrawler: Sendable, Equatable, Identifiable {
  public let id: RegisteredTrawlerIdentity
  public let registeredTrawlerDisplayName: String

  fileprivate init(id: RegisteredTrawlerIdentity, registeredTrawlerDisplayName: String) {
    self.id = id
    self.registeredTrawlerDisplayName =
      registeredTrawlerDisplayName.isEmpty
      ? id.registeredTrawlerIdentity : registeredTrawlerDisplayName
  }
}

public enum TrawlerRestingCopy {
  public static func trawlers(
    from statuses: [TrawlerStatus],
    failures: [TrawlerOperationFailure],
    trawlersSkippedFromOperation: [TrawlerSkippedFromOperation]
  ) -> [RestingTrawler] {
    var seen = Set<RegisteredTrawlerIdentity>()
    let trawlers =
      statuses.map {
        RestingTrawler(
          id: $0.id,
          registeredTrawlerDisplayName: $0.registeredTrawlerManifest.registeredTrawlerDisplayName)
      }
      + failures.map {
        RestingTrawler(
          id: $0.failedTrawler, registeredTrawlerDisplayName: $0.registeredTrawlerDisplayName)
      }
      + trawlersSkippedFromOperation.map {
        RestingTrawler(
          id: $0.skippedTrawler, registeredTrawlerDisplayName: $0.registeredTrawlerDisplayName)
      }
    return trawlers.filter { seen.insert($0.id).inserted }
  }
}
