import Foundation
import Testing

@testable import Trawl

struct BuildIdentityTests {
  private let commit = "cca479dc70f9cbf4ba387ac8d7aae1f96769f290"

  @Test func buildIdentityPresentsTheVersionAndPinnedSource() throws {
    let identity = BuildIdentity(version: "0.1.0", gitCommit: commit)

    #expect(identity.displayName == "Version 0.1.0")
    #expect(
      BuildIdentity.repositoryURL.absoluteString == "https://github.com/opentrawl/opentrawl")
    #expect(
      identity.sourceURL?.absoluteString == "https://github.com/opentrawl/opentrawl/tree/\(commit)")
  }

  @Test func localChangesAreVisibleAndDoNotPretendTheCommitIsTheExactBuild() {
    let identity = BuildIdentity(
      version: "0.1.0",
      gitCommit: commit,
      hasLocalChanges: true,
      isDevelopmentBuild: true
    )
    let prompt = AgentPrompts.auditBuild(identity)

    #expect(identity.displayName == "Development build")
    #expect(prompt.contains("based on Git commit"))
    #expect(prompt.contains("includes uncommitted changes"))
    #expect(prompt.contains("this exact development build"))
    #expect(prompt.contains("does not check for software updates automatically"))
    #expect(prompt.contains("Not part of this development build"))
    #expect(
      prompt.contains(
        "The link does not show this build's local changes, so it cannot establish what those changes do."
      ))
    #expect(!prompt.contains("built from Git commit"))
    #expect(!prompt.contains("at the exact commit above"))
    #expect(!prompt.contains("this exact alpha build"))
  }
}
