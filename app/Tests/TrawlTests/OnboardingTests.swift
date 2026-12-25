import Foundation
import Testing

@testable import Trawl

@Suite(.serialized)
struct OnboardingTests {
  @MainActor
  @Test func onboardingCheckpointSurvivesAnAppUpdate() {
    let suite = "OnboardingTests.\(UUID().uuidString)"
    let defaults = UserDefaults(suiteName: suite)!
    defer { defaults.removePersistentDomain(forName: suite) }
    defaults.set(OnboardingStage.permission.rawValue, forKey: OnboardingModel.checkpointKey)

    let onboarding = OnboardingModel(
      defaults: defaults,
      openFullDiskAccess: {}
    )

    #expect(onboarding.stage == .permission)
  }

  @MainActor
  @Test func resetReturnsToWelcomeAndClearsCompletion() {
    let suite = "OnboardingTests.\(UUID().uuidString)"
    let defaults = UserDefaults(suiteName: suite)!
    defer { defaults.removePersistentDomain(forName: suite) }
    let onboarding = OnboardingModel(
      defaults: defaults,
      openFullDiskAccess: {}
    )
    onboarding.complete()
    #expect(onboarding.isComplete)

    onboarding.reset()

    #expect(onboarding.stage == .welcome)
    #expect(!defaults.bool(forKey: OnboardingModel.completionKey))
    #expect(defaults.string(forKey: OnboardingModel.checkpointKey) == nil)
  }
}
