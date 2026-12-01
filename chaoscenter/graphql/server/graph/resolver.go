package graph

import (
	"context"

	"github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/database/mongodb/authConfig"

	chaos_experiment2 "github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/chaos_experiment/ops"

	"github.com/99designs/gqlgen/graphql"
	"github.com/litmuschaos/litmus/chaoscenter/graphql/server/graph/generated"
	"github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/agent_registry"
	"github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/agenthub"
	"github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/apphub"
	"github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/authorization"
	"github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/certification"
	"github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/chaos_experiment/handler"
	chaos_experiment_run2 "github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/chaos_experiment_run"
	runHandler "github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/chaos_experiment_run/handler"
	"github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/chaos_infrastructure"
	"github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/chaoshub"
	"github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/database/mongodb"
	"github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/database/mongodb/chaos_experiment"
	"github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/database/mongodb/chaos_experiment_run"
	dbSchemaChaosHub "github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/database/mongodb/chaos_hub"
	dbChaosInfra "github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/database/mongodb/chaos_infrastructure"
	"github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/database/mongodb/environments"
	dbSchemaFaultStudio "github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/database/mongodb/fault_studio"
	gitops2 "github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/database/mongodb/gitops"
	image_registry2 "github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/database/mongodb/image_registry"
	dbModelConfig "github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/database/mongodb/model_config"
	dbSchemaProbe "github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/database/mongodb/probe"
	envHandler "github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/environment/handler"
	"github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/fault_studio"
	"github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/faultcatalog"
	gitops3 "github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/gitops"
	"github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/image_registry"
	"github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/model_config"
	probe "github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/probe/handler"
	"github.com/litmuschaos/litmus/chaoscenter/graphql/server/pkg/runlogs"
	"github.com/litmuschaos/litmus/chaoscenter/graphql/server/utils"
	"github.com/sirupsen/logrus"
)

// This file will not be regenerated automatically.
//
// It serves as dependency injection for your app, add any dependencies you require here.

type Resolver struct {
	chaosHubService            chaoshub.Service
	imageRegistryService       image_registry.Service
	chaosInfrastructureService chaos_infrastructure.Service
	chaosExperimentService     chaos_experiment2.Service
	choasExperimentRunService  chaos_experiment_run2.Service
	gitopsService              gitops3.Service
	chaosExperimentHandler     handler.ChaosExperimentHandler
	chaosExperimentRunHandler  runHandler.ChaosExperimentRunHandler
	environmentService         envHandler.EnvironmentHandler
	probeService               probe.Service
	agentRegistryService       agent_registry.Service
	faultStudioService         fault_studio.Service
	faultCatalogService        faultcatalog.Service
	agentHubService            agenthub.Service
	appHubService              apphub.Service
	certificationService       *certification.Service
	modelConfigService         model_config.Service
	runLogService              *runlogs.Service
}

func NewConfig(mongodbOperator mongodb.MongoOperator) generated.Config {
	//operator
	chaosHubOperator := dbSchemaChaosHub.NewChaosHubOperator(mongodbOperator)
	chaosInfraOperator := dbChaosInfra.NewInfrastructureOperator(mongodbOperator)
	chaosExperimentOperator := chaos_experiment.NewChaosExperimentOperator(mongodbOperator)
	chaosExperimentRunOperator := chaos_experiment_run.NewChaosExperimentRunOperator(mongodbOperator)
	gitopsOperator := gitops2.NewGitOpsOperator(mongodbOperator)
	imageRegistryOperator := image_registry2.NewImageRegistryOperator(mongodbOperator)
	EnvironmentOperator := environments.NewEnvironmentOperator(mongodbOperator)
	probeOperator := dbSchemaProbe.NewChaosProbeOperator(mongodbOperator)
	agentRegistryOperator := agent_registry.NewOperator(mongodbOperator.(*mongodb.MongoOperations).MongoClient.Database)

	//service
	probeService := probe.NewProbeService(probeOperator)
	// Fault capability catalog — backs the Chaos Studio builder's app/agent/fault
	// gating and the server-side validator on the experiment Save/Run path.
	faultCatalogService := faultcatalog.NewService()
	chaosHubService := chaoshub.NewService(chaosHubOperator)
	chaosInfrastructureService := chaos_infrastructure.NewChaosInfrastructureService(chaosInfraOperator, EnvironmentOperator)
	// LLM Models registry: MongoDB holds the record, LiteLLM the keys. Its
	// alias check gates experiment save and run.
	modelConfigService := model_config.NewService(
		dbModelConfig.NewModelConfigOperator(mongodbOperator),
		model_config.NewLiteLLMClient(model_config.AdminURL(utils.Config.LitellmAdminUrl, utils.Config.OpenaiBaseUrl), utils.Config.LitellmMasterKey),
		chaosExperimentRunOperator,
		chaosExperimentOperator,
	)
	chaosExperimentService := chaos_experiment2.NewChaosExperimentService(chaosExperimentOperator, chaosInfraOperator, chaosExperimentRunOperator, probeService, agentRegistryOperator, faultCatalogService, chaosHubService.GetFaultConfiguration, modelConfigService.ValidateAliases)
	chaosExperimentRunService := chaos_experiment_run2.NewChaosExperimentRunService(chaosExperimentOperator, chaosInfraOperator, chaosExperimentRunOperator)
	gitOpsService := gitops3.NewGitOpsService(gitopsOperator, chaosExperimentService, *chaosExperimentOperator)
	imageRegistryService := image_registry.NewImageRegistryService(imageRegistryOperator)
	environmentService := envHandler.NewEnvironmentService(EnvironmentOperator)

	// Initialize Fault Studio dependencies
	faultStudioOperator := dbSchemaFaultStudio.NewFaultStudioOperator(mongodbOperator)
	faultStudioService := fault_studio.NewService(faultStudioOperator, chaosHubOperator)

	// Initialize Agent Registry dependencies
	agentRegistryValidator := agent_registry.NewValidator(agentRegistryOperator)
	langfuseClient := agent_registry.NewLangfuseClient("", "", "") // Empty config - disabled
	agentRegistryService := agent_registry.NewService(agentRegistryOperator, agentRegistryValidator, langfuseClient, nil)

	// Initialize AgentHub and AppsHub services
	agentHubService := agenthub.NewService(agentRegistryService)
	appHubService := apphub.NewService()
	runLogService, err := runlogs.NewService(mongodbOperator.(*mongodb.MongoOperations).MongoClient.Database)
	if err != nil {
		logrus.WithError(err).Fatal("initialize experiment run log storage")
	}

	// Initialize Certification orchestrator (poller-based workflow that
	// drives the four certifier APIs and persists state in MongoDB).
	certificationOperator := certification.NewOperator(
		mongodbOperator,
		mongodb.CertificateExperimentsCollection,
		mongodb.CertificateRunWorkflowsCollection,
		mongodb.CertificateAggregationWorkflowsCollection,
	)
	certificationService := certification.NewService(
		certificationOperator,
		certification.NewClient(utils.Config.CertifierBaseURL),
	)

	//handler
	chaosExperimentHandler := handler.NewChaosExperimentHandler(chaosExperimentService, chaosExperimentRunService, chaosInfrastructureService, gitOpsService, chaosExperimentOperator, chaosExperimentRunOperator, probeService, mongodbOperator)
	chaosExperimentHandler.SetRunLogService(runLogService)
	choasExperimentRunHandler := runHandler.NewChaosExperimentRunHandler(chaosExperimentRunService, chaosInfrastructureService, gitOpsService, chaosExperimentOperator, chaosExperimentRunOperator, probeService, mongodbOperator, agentRegistryOperator)
	// Wire optional certification orchestrator so terminal experiment runs
	// auto-trigger the bucketing-extraction pipeline (no UI call required).
	choasExperimentRunHandler.SetCertificationService(certificationService)
	choasExperimentRunHandler.SetFaultConfigurationProvider(chaosHubService.GetFaultConfiguration)
	choasExperimentRunHandler.SetModelAliasValidator(modelConfigService.ValidateAliases)
	// Finishes registry writes LiteLLM did not confirm, and notices models it
	// lost. Runs for the life of the server.
	go modelConfigService.RunReconciler(context.Background())

	config := generated.Config{
		Resolvers: &Resolver{
			chaosHubService:            chaosHubService,
			certificationService:       certificationService,
			chaosInfrastructureService: chaosInfrastructureService,
			chaosExperimentService:     chaosExperimentService,
			choasExperimentRunService:  chaosExperimentRunService,
			imageRegistryService:       imageRegistryService,
			environmentService:         environmentService,
			gitopsService:              gitOpsService,
			chaosExperimentHandler:     *chaosExperimentHandler,
			chaosExperimentRunHandler:  *choasExperimentRunHandler,
			probeService:               probeService,
			agentRegistryService:       agentRegistryService,
			faultStudioService:         faultStudioService,
			faultCatalogService:        faultCatalogService,
			agentHubService:            agentHubService,
			appHubService:              appHubService,
			modelConfigService:         modelConfigService,
			runLogService:              runLogService,
		}}

	config.Directives.Authorized = func(ctx context.Context, obj interface{}, next graphql.Resolver) (interface{}, error) {
		token := ctx.Value(authorization.AuthKey).(string)
		salt, err := authConfig.NewAuthConfigOperator(mongodb.Operator).GetAuthConfig(context.Background())
		if err != nil {
			return "", err
		}
		user, err := authorization.UserValidateJWT(token, salt.Value)
		if err != nil {
			return nil, err
		}

		newCtx := context.WithValue(ctx, authorization.UserClaim, user)

		return next(newCtx)
	}
	return config
}

// GetInfrastructureService returns the chaos infrastructure service for use in main initialization
func (r *Resolver) GetInfrastructureService() chaos_infrastructure.Service {
	return r.chaosInfrastructureService
}

// GetChaosExperimentRunHandler returns the experiment run handler for use in main initialization
func (r *Resolver) GetChaosExperimentRunHandler() *runHandler.ChaosExperimentRunHandler {
	return &r.chaosExperimentRunHandler
}
