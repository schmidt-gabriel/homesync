import HomeSyncKit
import SwiftUI

struct SettingsView: View {
    @Bindable var model: AppModel

    var body: some View {
        TabView {
            ServerSettings(model: model)
                .tabItem { Label("Server", systemImage: "server.rack") }

            GeneralSettings(model: model)
                .tabItem { Label("General", systemImage: "gearshape") }
        }
        .frame(width: 460)
    }
}

private struct ServerSettings: View {
    @Bindable var model: AppModel
    @State private var draftURL = ""
    @State private var draftToken = ""

    var body: some View {
        Form {
            Section {
                TextField("Server URL", text: $draftURL, prompt: Text("https://homelab.local:8420"))
                    .textContentType(.URL)

                SecureField("Device token", text: $draftToken)

                Text("""
                    Create a token on the server with `homesync device add <name>`, or from its \
                    admin page. It is shown once and cannot be recovered, so paste it now.
                    """)
                    .font(.caption)
                    .foregroundStyle(.secondary)
            } header: {
                Text("Connection")
            }

            // HomeSync is built for a home network, so plain HTTP is the
            // ordinary case and gets stated plainly rather than flagged. The
            // one thing worth saying is where the assumption stops holding.
            if !draftURL.isEmpty, !draftURL.lowercased().hasPrefix("https") {
                Label(
                    "Unencrypted, which is fine on your own network. Use https:// "
                        + "if this server is reachable from outside it.",
                    systemImage: "house")
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }

            Section {
                HStack {
                    status

                    Spacer()

                    Button("Apply") {
                        Task { await model.applyServerSettings(url: draftURL, token: draftToken) }
                    }
                    .keyboardShortcut(.defaultAction)
                    .disabled(!hasChanges || isChecking)
                }
            }
        }
        .formStyle(.grouped)
        .onAppear {
            // Edited in a draft so a half-typed URL never restarts the engine
            // on every keystroke.
            draftURL = model.serverURL
            draftToken = model.token
        }
        .onChange(of: draftURL) { model.clearConnectionCheck() }
        .onChange(of: draftToken) { model.clearConnectionCheck() }
    }

    /// Apply stays disabled while the fields still match what is saved: with
    /// nothing to apply, pressing it would restart the engine for no reason and
    /// tell the user nothing.
    private var hasChanges: Bool {
        let url = draftURL.trimmingCharacters(in: .whitespaces)
        let token = draftToken.trimmingCharacters(in: .whitespaces)

        guard !url.isEmpty, !token.isEmpty else { return false }
        return url != model.serverURL || token != model.token
    }

    private var isChecking: Bool { model.connectionCheck == .checking }

    @ViewBuilder
    private var status: some View {
        switch model.connectionCheck {
        case .none:
            EmptyView()

        case .checking:
            HStack(spacing: 6) {
                ProgressView().controlSize(.small)
                Text("Connecting…")
            }
            .font(.caption)
            .foregroundStyle(.secondary)

        case .connected:
            Label("Connected", systemImage: "checkmark.circle.fill")
                .font(.caption)
                .foregroundStyle(.green)

        case .failed(let reason):
            Label(reason, systemImage: "exclamationmark.triangle.fill")
                .font(.caption)
                .foregroundStyle(.red)
                .fixedSize(horizontal: false, vertical: true)
        }
    }
}

private struct GeneralSettings: View {
    @Bindable var model: AppModel
    @State private var draftFolder = ""
    @State private var draftMaxDeletes = AppModel.defaultMaxDeletes
    @State private var draftMaxPercent = AppModel.defaultMaxDeletePercent

    var body: some View {
        Form {
            Section {
                // Typed as well as picked. A panel cannot reach a folder that
                // does not exist yet, or one on a volume that is not mounted
                // right now, and both are reasonable things to configure.
                TextField(
                    "Sync folder",
                    text: $draftFolder,
                    prompt: Text(AppModel.defaultFolder))
                    .font(.caption.monospaced())

                HStack {
                    Button("Choose…") { chooseFolder() }
                    Button("Use Default") { draftFolder = AppModel.defaultFolder }
                        .disabled(expanded == AppModel.defaultFolder)

                    Spacer()

                    Button("Move") { apply() }
                        .disabled(!hasChanges)
                }

                if hasChanges {
                    Text("""
                        Changing this starts over: HomeSync downloads everything into the \
                        new folder. The old one is left exactly as it is.
                        """)
                        .font(.caption)
                        .foregroundStyle(.secondary)
                        .fixedSize(horizontal: false, vertical: true)
                }
            } header: {
                Text("Files")
            }

            Section {
                LabeledContent("At most") {
                    HStack(spacing: 4) {
                        TextField("", value: $draftMaxDeletes, format: .number)
                            .frame(width: 70)
                            .multilineTextAlignment(.trailing)
                        Text("files")
                    }
                }

                LabeledContent("and at most") {
                    HStack(spacing: 4) {
                        TextField("", value: $draftMaxPercent, format: .number)
                            .frame(width: 70)
                            .multilineTextAlignment(.trailing)
                        Text("% of the folder")
                    }
                }

                HStack {
                    Text("""
                        A sync that would delete more than this pauses and asks first. \
                        The smaller of the two applies.
                        """)
                        .font(.caption)
                        .foregroundStyle(.secondary)
                        .fixedSize(horizontal: false, vertical: true)

                    Spacer()

                    Button("Use Default") {
                        draftMaxDeletes = AppModel.defaultMaxDeletes
                        draftMaxPercent = AppModel.defaultMaxDeletePercent
                    }
                    Button("Apply") { applyLimits() }
                        .disabled(!limitsChanged)
                }
            } header: {
                Text("Deletion safety")
            }

            Section {
                Toggle("Start HomeSync at login", isOn: Binding(
                    get: { model.launchesAtLogin },
                    set: { model.setLaunchesAtLogin($0) }
                ))

                if let problem = model.loginItemProblem {
                    Label(problem, systemImage: "exclamationmark.triangle")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                        .fixedSize(horizontal: false, vertical: true)

                    Button("Open Login Items…") { model.openLoginItemsSettings() }
                }
            } header: {
                Text("Startup")
            }

            Section {
                LabeledContent("Version") {
                    Text(AppModel.version)
                        .font(.caption.monospaced())
                        .textSelection(.enabled)
                }
            } header: {
                Text("About")
            }
        }
        .formStyle(.grouped)
        .onAppear {
            draftFolder = model.syncFolder
            draftMaxDeletes = model.maxDeletesPerPull
            draftMaxPercent = model.maxDeletePercent
            model.refreshLaunchesAtLogin()
        }
        // The settings window is kept alive once opened, so `onAppear` fires
        // once and would not notice the login item being changed in System
        // Settings in between.
        .onReceive(NotificationCenter.default.publisher(
            for: NSApplication.didBecomeActiveNotification)) { _ in
            model.refreshLaunchesAtLogin()
        }
    }

    /// A typed path may well use `~`, and may have picked up whitespace from a
    /// copy and paste.
    private var expanded: String {
        (draftFolder.trimmingCharacters(in: .whitespaces) as NSString).expandingTildeInPath
    }

    private var hasChanges: Bool {
        !expanded.isEmpty && expanded.hasPrefix("/") && expanded != model.syncFolder
    }

    private func apply() {
        guard hasChanges else { return }
        model.syncFolder = expanded
        draftFolder = expanded
        model.restart()
    }

    /// Below one file, or one percent, every deletion would pause; above a
    /// hundred percent means nothing more than a hundred does.
    private var limitsChanged: Bool {
        draftMaxDeletes >= 1 && (1...100).contains(draftMaxPercent)
            && (draftMaxDeletes != model.maxDeletesPerPull
                || draftMaxPercent != model.maxDeletePercent)
    }

    /// The engine reads its limits once, so new ones take a restart. That is
    /// also what makes a raised limit settle a pause that is already showing.
    private func applyLimits() {
        guard limitsChanged else { return }
        model.maxDeletesPerPull = draftMaxDeletes
        model.maxDeletePercent = draftMaxPercent
        model.restart()
    }

    private func chooseFolder() {
        let panel = NSOpenPanel()
        panel.canChooseDirectories = true
        panel.canChooseFiles = false
        panel.canCreateDirectories = true
        panel.directoryURL = URL(fileURLWithPath: model.syncFolder)
        panel.prompt = "Select"

        guard panel.runModal() == .OK, let url = panel.url else { return }
        draftFolder = url.path
    }
}
