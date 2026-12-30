package server

import "github.com/danielgtaylor/huma/v2"

func (s *Server) registerTypedAPIRoutes() {
	s.api.UseMiddleware(s.humaRequestInfoMiddleware)

	s.registerHealthRoutes()
	s.registerDaemonRoutes()
	s.registerSessionRoutes()
	s.registerCommitRoutes()
	s.registerSessionAnnotationRoutes()
	s.registerAnalyticsRoutes()
	s.registerActivityRoutes()
	s.registerDataRoutes()
	s.registerRecentFileActivityRoutes()
	s.registerTrendsRoutes()
	s.registerUsageRoutes()
	s.registerInsightsRoutes()
	s.registerFrictionRoutes()
	s.registerKataRoutes()
	s.registerSearchRoutes()
	s.registerRecallRoutes()
	s.describeTransferRoutes()
	s.describeSessionPushRoute()
	s.describeStartupProbe()
	s.registerSecretsRoutes()
	s.registerMetadataRoutes()
	s.registerSyncRoutes()
	s.registerRemoteSyncRoutes()
	s.registerRawSyncRoutes()
	s.registerCodexCloudRoutes()
	s.registerPushRoutes()
	s.registerConfigRoutes()
	s.registerSettingsRoutes()
	s.registerStarredRoutes()
	s.registerPinRoutes()
	s.registerImportRoutes()
	s.registerConversationExportRoutes()
	s.registerChangeStreamRoutes()
	s.registerAssetRoutes()
	s.registerEmbeddingsRoutes()
	s.registerImageTextRoutes()
}

func configureRouteGroup(group *huma.Group, tag string) {
	group.UseSimpleModifier(func(op *huma.Operation) {
		op.Tags = []string{tag}
		op.OperationID = operationID(op.Method, op.Path)
	})
}
