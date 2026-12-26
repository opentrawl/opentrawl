import OpenTrawlMobileCore
import SwiftUI
import TrawlClient
import TrawlSearchCore

struct ArchiveTab: View {
    @Bindable var store: MobileAppStore
    @State private var path: [ArchiveRoute] = []
    @State private var showsConnection = false

    var body: some View {
        NavigationStack(path: $path) {
            Group {
                if let transport = store.transport {
                    ArchiveHomeView(store: store, transport: transport, path: $path)
                        .id("\(store.serverBaseURL?.absoluteString ?? "")-\(store.connectionRevision)")
                } else {
                    ArchiveConnectionForm(store: store, isFirstRun: true)
                        .navigationTitle("Mac")
                }
            }
            .toolbar {
                if store.isConnectedToHome {
                    ToolbarItem(placement: .topBarLeading) {
                        Button { showsConnection = true } label: {
                            Label("Archive Host", systemImage: "macmini")
                        }
                        .accessibilityIdentifier("archive-host")
                    }
                }
            }
            .navigationDestination(for: ArchiveRoute.self) { route in
                switch route {
                case let .browse(browse):
                    if let transport = store.transport {
                        ArchiveBrowseView(store: store, transport: transport, browse: browse)
                    }
                case let .record(record):
                    ArchiveRecordScreen(route: record, store: store)
                }
            }
        }
        .sheet(isPresented: $showsConnection) {
            NavigationStack {
                ArchiveConnectionForm(store: store, isFirstRun: false) { showsConnection = false }
                    .navigationTitle("Archive Host")
                    .navigationBarTitleDisplayMode(.inline)
                    .toolbar { ToolbarItem(placement: .cancellationAction) { Button("Done") { showsConnection = false } } }
            }
        }
        .sheet(item: $store.pendingPairRequest) { request in
            NavigationStack {
                ArchiveConnectionForm(store: store, isFirstRun: false, pairRequest: request) {
                    store.pendingPairRequest = nil
                }
                .navigationTitle("Pair with Mac")
                .navigationBarTitleDisplayMode(.inline)
                .toolbar { ToolbarItem(placement: .cancellationAction) { Button("Cancel") { store.pendingPairRequest = nil } } }
            }
        }
        .tint(TrawlDesign.Colors.selectBlue)
        .onChange(of: store.serverBaseURL) { path = [] }
    }
}

private struct ArchiveHomeView: View {
    let store: MobileAppStore
    @Binding var path: [ArchiveRoute]
    @State private var search: ArchiveSearch
    @State private var showsDates = false
    @State private var isSearchPresented = false

    init(store: MobileAppStore, transport: any RemoteArchiveHomeTransport, path: Binding<[ArchiveRoute]>) {
        self.store = store
        _path = path
        _search = State(initialValue: ArchiveSearch(client: transport))
    }

    private var isSearching: Bool { !search.trimmedQuery.isEmpty || search.interaction.hasActiveDateRange }

    var body: some View {
        Group {
            if isSearching {
                ArchiveResultsList(search: search, apps: store.homeSources) { showsDates = true }
            } else if store.homeSources.isEmpty && store.homeStatus == nil {
                statusPlaceholder
            } else {
                ArchiveOverviewView(store: store) { path.append(.browse($0)) }
                    .refreshable { await store.refreshHomeStatus() }
            }
        }
        .navigationTitle(store.homeHostName)
        .navigationBarTitleDisplayMode(.inline)
        .searchable(
            text: Bindable(search.interaction).query,
            isPresented: $isSearchPresented,
            placement: .navigationBarDrawer(displayMode: .always),
            prompt: "Search \(store.homeHostName)"
        )
        .autocorrectionDisabled()
        .textInputAutocapitalization(.never)
        .toolbar {
            ToolbarItem(placement: .topBarTrailing) { ArchiveDateButton(search: search, isPresented: $showsDates) }
        }
        .sheet(isPresented: $showsDates) { ArchiveDateRangeSheet(search: search) }
        .onChange(of: isSearchPresented) { _, presented in
            if !presented {
                search.interaction.applyScopeAndDateRange(
                    registeredTrawler: nil,
                    earliestInclusive: nil,
                    latestInclusive: nil
                )
            }
        }
        .task(id: search.key) {
            guard isSearching else { return }
            await search.run()
        }
        .task {
            await store.adoptICloudPairingIfAvailable()
            if store.homeStatus == nil && store.homeSources.isEmpty {
                await store.refreshHomeStatus()
            }
        }
        .onChange(of: store.requestedSearchQuery) { _, query in
            guard let query else { return }
            search.interaction.query = query
            store.requestedSearchQuery = nil
        }
    }

    @ViewBuilder private var statusPlaceholder: some View {
        if let error = store.homeStatusError {
            ContentUnavailableView {
                Label("\(store.homeHostName) Didn't Answer", systemImage: "exclamationmark.circle")
            } description: {
                Text(error)
            } actions: {
                Button("Try Again") { Task { await store.refreshHomeStatus() } }.buttonStyle(.borderedProminent)
            }
        } else {
            ProgressView("Reading \(store.homeHostName)…").frame(maxWidth: .infinity, maxHeight: .infinity)
        }
    }
}

private struct ArchiveBrowseView: View {
    let store: MobileAppStore
    @State private var search: ArchiveSearch
    @State private var showsDates = false

    init(store: MobileAppStore, transport: any RemoteArchiveHomeTransport, browse: ArchiveBrowse) {
        self.store = store
        _search = State(initialValue: ArchiveSearch(client: transport, browse: browse))
    }

    private var scopeName: String? {
        search.interaction.registeredTrawler.flatMap { id in store.homeSources.first { $0.id == id }?.displayName }
    }

    var body: some View {
        ArchiveResultsList(search: search, apps: store.homeSources) { showsDates = true }
            .navigationTitle(scopeName ?? "All Items")
            .navigationBarTitleDisplayMode(.inline)
            .searchable(
                text: Bindable(search.interaction).query,
                placement: .navigationBarDrawer(displayMode: .always),
                prompt: "Search \(scopeName ?? store.homeHostName)"
            )
            .autocorrectionDisabled()
            .textInputAutocapitalization(.never)
            .sheet(isPresented: $showsDates) { ArchiveDateRangeSheet(search: search) }
            .task(id: search.key) { await search.run() }
    }
}

struct ArchiveConnectionForm: View {
    let store: MobileAppStore
    let isFirstRun: Bool
    var pairRequest: HomeArchivePairRequest?
    var onDone: () -> Void = {}

    @State private var address = ""
    @State private var token = ""
    @State private var isConnecting = false
    @State private var error: String?
    @State private var confirmForget = false

    var body: some View {
        Form {
            Section {
                VStack(alignment: .leading, spacing: 8) {
                    HStack(spacing: 10) {
                        Image("BrandMark").resizable().scaledToFit().frame(width: 34, height: 34).accessibilityHidden(true)
                        Text(pairRequest == nil ? "Connect to your archive Mac" : "Pair with \(hostLabel)?")
                            .font(TrawlDesign.Typography.itemTitle)
                    }
                    Text("Search your Mac's archive, view full photos, and push Apple Health batches over Tailscale.")
                        .font(TrawlDesign.Typography.meta)
                        .foregroundStyle(.secondary)
                }
                .padding(.vertical, 4)
            }
            if !isFirstRun, let url = store.serverBaseURL, store.isConnectedToHome, pairRequest == nil {
                Section("Connected") {
                    LabeledContent("Mac", value: store.homeHostName)
                    LabeledContent("Address") {
                        Text(url.absoluteString).font(TrawlDesign.Typography.code).lineLimit(1).truncationMode(.middle)
                    }
                }
            }
            Section {
                TextField("http://your-mac.your-tailnet.ts.net:7391", text: $address)
                    .font(TrawlDesign.Typography.code)
                    .keyboardType(.URL)
                    .textContentType(.URL)
                    .autocorrectionDisabled()
                    .textInputAutocapitalization(.never)
                SecureField(store.hasSavedToken(for: address) ? "Saved on this iPhone (leave blank)" : "Access token", text: $token)
                    .font(TrawlDesign.Typography.code)
                    .textContentType(.password)
                    .autocorrectionDisabled()
                    .textInputAutocapitalization(.never)
                    .onSubmit(connect)
                if pairRequest == nil {
                    Button("Paste Pairing Link", systemImage: "doc.on.clipboard") { pastePairingLink() }
                }
            } header: {
                Text("Server")
            } footer: {
                VStack(alignment: .leading, spacing: 6) {
                    if let url = RemoteArchiveEndpointConfiguration.normalizedServerBaseURL(from: address),
                       !RemoteArchiveEndpointConfiguration.usesEncryptedOrLoopbackTransport(for: url) {
                        Text("Plain http:// works only over Tailscale (.ts.net). Use your Mac's Tailscale name or https://.")
                            .foregroundStyle(TrawlDesign.Colors.warningAmberText)
                    }
                    Text("On your archive Mac, run `trawl token create iphone --sources=all --ingest=all` and paste its token here.")
                }
            }
            if let error {
                Section { Text(error).foregroundStyle(TrawlDesign.Colors.matchRed) }
            }
            Section {
                Button(action: connect) {
                    HStack {
                        Spacer()
                        if isConnecting { ProgressView().padding(.trailing, 6) }
                        Text(isConnecting ? "Checking…" : (pairRequest == nil ? "Connect" : "Pair"))
                            .font(.body.weight(.semibold))
                        Spacer()
                    }
                }
                .disabled(isConnecting || address.trimmingCharacters(in: .whitespaces).isEmpty)
            }
            if !isFirstRun, store.serverBaseURL != nil, pairRequest == nil {
                Section {
                    Button("Forget This Mac", role: .destructive) { confirmForget = true }
                }
            }
        }
        .alert("Forget \(store.homeHostName)?", isPresented: $confirmForget) {
            Button("Forget", role: .destructive) {
                store.forgetHome()
                onDone()
            }
            Button("Cancel", role: .cancel) {}
        } message: {
            Text("Its token is deleted from this iPhone. Nothing on the Mac changes.")
        }
        .onAppear {
            if let pairRequest {
                address = pairRequest.serverAddress
                token = pairRequest.bearerToken
            } else if address.isEmpty {
                address = store.serverBaseURL?.absoluteString ?? MobileAppStore.defaultSuggestedServerAddress
            }
        }
    }

    private var hostLabel: String {
        RemoteArchiveEndpointConfiguration.normalizedServerBaseURL(from: address)
            .map(RemoteArchiveEndpointConfiguration.shortDisplayHostName(for:)) ?? "this Mac"
    }

    private func pastePairingLink() {
        guard let text = UIPasteboard.general.string, let request = HomeArchivePairRequest(text: text) else {
            error = "The clipboard has no opentrawl://pair link."
            return
        }
        address = request.serverAddress
        token = request.bearerToken
        error = nil
    }

    private func connect() {
        guard !isConnecting else { return }
        isConnecting = true
        error = nil
        Task {
            defer { isConnecting = false }
            do {
                try await store.connectHome(address: address, token: token)
                token = ""
                onDone()
            } catch {
                self.error = error.localizedDescription
            }
        }
    }
}
