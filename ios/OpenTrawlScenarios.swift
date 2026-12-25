import OpenTrawlMobileCore
import SwiftUI

struct OpenTrawlScenarios: StebeApplicationScenarios {
    var applicationIdentifier: String { "org.opentrawl.ios" }
    var applicationDisplayName: String { "OpenTrawl" }
    var defaultScenarioIdentifier: String { "connected-archive" }

    // Catalyst UIKit throws when presenting sheets/search controllers inside a
    // UIUserInterfaceIdiomPhone-overridden window, so keep exploreTransitions
    // off until the frontend is rebuilt natively in Stebe.
    var scenarios: [StebeScenario] {
        [
            StebeScenario(
                id: "connected-archive",
                title: "Connected Mac Archive & Health Up To Date",
                exploreTransitions: false,
                makeSession: {
                    StebeScenarioSession(
                        rootView: { OpenTrawlRootView(store: .sampleConnectedWithHealthUpToDate()) }
                    )
                }
            ),
            StebeScenario(
                id: "first-launch",
                title: "First Launch (Unpaired)",
                exploreTransitions: false,
                makeSession: {
                    StebeScenarioSession(
                        rootView: { OpenTrawlRootView(store: .sampleFirstLaunch()) }
                    )
                }
            ),
            StebeScenario(
                id: "health-backfill",
                title: "Apple Health Backfill In Progress",
                exploreTransitions: false,
                makeSession: {
                    StebeScenarioSession(
                        rootView: { OpenTrawlRootView(store: .sampleHealthBackfillInProgress()) }
                    )
                }
            ),
            StebeScenario(
                id: "offline-outbox",
                title: "Offline Queued Outbox",
                exploreTransitions: false,
                makeSession: {
                    StebeScenarioSession(
                        rootView: { OpenTrawlRootView(store: .sampleOfflineQueuedOutbox()) }
                    )
                }
            ),
        ]
    }
}
