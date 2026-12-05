import SwiftUI

struct EventsView: View {
    @EnvironmentObject private var store: GatewayStore
    @State private var selectedFilter: EventType? = nil
    @State private var selectedEvent: EventGroup?

    private var filteredEvents: [EventGroup] {
        guard let selectedFilter else { return store.events }
        return store.events.filter { $0.eventType == selectedFilter }
    }

    var body: some View {
        NavigationStack {
            ScrollView {
                VStack(alignment: .leading, spacing: 14) {
                    // Category filter pills
                    ScrollView(.horizontal, showsIndicators: false) {
                        HStack(spacing: 8) {
                            filterPill(title: "全部", type: nil)
                            ForEach(EventType.allCases) { t in
                                filterPill(title: t.displayTitle, type: t)
                            }
                        }
                    }

                    if filteredEvents.isEmpty {
                        ContentUnavailableView(
                            "暂无事件记录",
                            systemImage: "film.stack",
                            description: Text("当前筛选条件下没有视频事件")
                        )
                        .padding(.top, 40)
                    } else {
                        VStack(spacing: 0) {
                            ForEach(Array(filteredEvents.enumerated()), id: \.element.id) { idx, ev in
                                Button {
                                    selectedEvent = ev
                                } label: {
                                    EventRowCell(event: ev)
                                }
                                .buttonStyle(.plain)

                                if idx < filteredEvents.count - 1 {
                                    Divider().padding(.leading, 14)
                                }
                            }
                        }
                        .background(Color(.systemBackground))
                        .clipShape(RoundedRectangle(cornerRadius: 13, style: .continuous))
                    }
                }
                .padding(.horizontal, 16)
                .padding(.vertical, 12)
            }
            .background(Color(.systemGroupedBackground))
            .navigationTitle("事件记录")
            .refreshable {
                await store.refreshAll()
            }
            .sheet(item: $selectedEvent) { ev in
                EventDetailView(event: ev)
            }
            .task(id: store.pendingEventId) {
                guard let targetId = store.pendingEventId, !targetId.isEmpty else { return }
                if let existing = store.events.first(where: { $0.id == targetId }) {
                    selectedEvent = existing
                    store.pendingEventId = nil
                    return
                }
                if let fetched = try? await store.client?.fetchEvent(id: targetId) {
                    selectedEvent = fetched
                    store.pendingEventId = nil
                    await store.refreshAll()
                    return
                }
                await store.refreshAll()
                if let loaded = store.events.first(where: { $0.id == targetId }) {
                    selectedEvent = loaded
                }
                store.pendingEventId = nil
            }
        }
    }

    private func filterPill(title: String, type: EventType?) -> some View {
        let active = selectedFilter == type
        return Button {
            selectedFilter = type
        } label: {
            Text(title)
                .font(.subheadline.weight(.medium))
                .foregroundStyle(active ? .white : .secondary)
                .padding(.horizontal, 14)
                .padding(.vertical, 7)
                .background(active ? Color.blue : Color(.systemBackground))
                .clipShape(Capsule())
        }
        .buttonStyle(.plain)
    }
}
