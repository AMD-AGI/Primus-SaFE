import { createRouter, createWebHistory } from 'vue-router'
import setupClusterGuard from './guards/clusterReady'
import setupAuthGuard from './guards/auth'

const router = createRouter({
  history: createWebHistory(import.meta.env.BASE_URL),
  routes: [
    {
      path: '/login',
      name: 'Login',
      component: () => import('../pages/Login/Login.vue'),
      meta: { hideMenu: true },
    },
    {
      path: '/login-admin',
      name: 'LoginAdmin',
      component: () => import('../pages/Login/Login.vue'),
    },
    {
      path: '/register',
      name: 'Register',
      component: () => import('../pages/Login/Register.vue'),
      meta: { hideMenu: true },
    },
    {
      path: '/sso-error',
      name: 'SSOError',
      component: () => import('../pages/Login/SSOError.vue'),
      meta: { hideMenu: true },
    },
    {
      path: '/error',
      name: 'ErrorPage',
      component: () => import('../pages/Error/ErrorPage.vue'),
    },
    {
      path: '/403',
      name: 'Forbidden',
      component: () => import('../pages/Error/Forbidden.vue'),
      meta: { hideMenu: true },
    },
    {
      // Outside the layout, like /403: no menu and no header. Not a public route; see auth.ts.
      path: '/no-access',
      name: 'NoAccess',
      component: () => import('../pages/NoAccess/NoAccessPage.vue'),
      meta: { hideMenu: true },
    },
    {
      path: '/',
      component: () => import('@/layouts/AppLayout.vue'),
      redirect: '/home',
      children: [
        {
          path: '/home',
          name: 'Homepage',
          component: () => import('../pages/Homepage/index.vue'),
        },
        {
          path: '/nodes',
          name: 'Nodes',
          component: () => import('../pages/Nodes/index.vue'),
        },
        {
          path: '/nodedetail',
          name: 'NodeDetail',
          component: () => import('../pages/Nodes/NodeDetail.vue'),
        },
        {
          path: '/clusters',
          name: 'Clusters',
          component: () => import('../pages/Clusters/index.vue'),
          meta: { requiresSystemAdmin: true },
        },
        {
          path: '/usage',
          name: 'Usage',
          component: () => import('../pages/Usage/index.vue'),
          meta: { requiresSystemAdmin: true },
        },
        {
          path: '/cluster/detail',
          name: 'clusterDetail',
          component: () => import('../pages/Clusters/ClusterDetail.vue'),
          meta: { requiresWorkspaceAdmin: true },
        },
        {
          path: '/training',
          name: 'PyTorch',
          component: () => import('../pages/Training/index.vue'),
        },
        {
          path: '/torchft',
          name: 'TorchFT',
          component: () => import('../pages/TorchFT/index.vue'),
        },
        {
          path: '/rayjob',
          name: 'RayJob',
          component: () => import('../pages/RayJob/index.vue'),
        },
        {
          path: '/monarch',
          name: 'Monarch',
          component: () => import('../pages/Monarch/index.vue'),
        },
        {
          path: '/sandbox-workload',
          name: 'SandboxWorkload',
          component: () => import('../pages/SandboxWorkload/index.vue'),
        },
        {
          path: '/authoring',
          name: 'Authoring',
          component: () => import('../pages/Authoring/index.vue'),
        },
        {
          path: '/cicd',
          name: 'CICD',
          component: () => import('../pages/CICD/index.vue'),
        },
        {
          path: '/infer',
          name: 'Infer',
          component: () => import('../pages/Infer/index.vue'),
        },
        {
          path: '/dynamo',
          name: 'Dynamo',
          component: () => import('../pages/Dynamo/index.vue'),
        },
        {
          path: '/infera',
          name: 'Infera',
          component: () => import('../pages/Infera/index.vue'),
        },
        {
          path: '/atom',
          name: 'Atom',
          component: () => import('../pages/Atom/index.vue'),
        },
        {
          path: '/sglang-router',
          name: 'SGLangRouter',
          component: () => import('../pages/SGLangRouter/index.vue'),
        },
        {
          path: '/cicd/detail',
          name: 'CICDDetail',
          component: () => import('../pages/CICD/CICDDetail.vue'),
        },
        {
          path: '/training/detail',
          name: 'PyTorchDetail',
          component: () => import('../pages/Training/TrainingDetail.vue'),
        },
        {
          path: '/torchft/detail',
          name: 'TorchFTDetail',
          component: () => import('../pages/TorchFT/TorchFTDetail.vue'),
        },
        {
          path: '/rayjob/detail',
          name: 'RayJobDetail',
          component: () => import('../pages/RayJob/RayJobDetail.vue'),
        },
        {
          path: '/monarch/detail',
          name: 'MonarchDetail',
          component: () => import('../pages/Monarch/MonarchDetail.vue'),
        },
        {
          path: '/sandbox-workload/detail',
          name: 'SandboxWorkloadDetail',
          component: () => import('../pages/Training/TrainingDetail.vue'),
        },
        {
          path: '/training/root-cause',
          name: 'PyTorchRootCause',
          component: () => import('../pages/Training/TrainingRootCauseDetail.vue'),
        },
        {
          path: '/authoring/detail',
          name: 'AuthoringDetail',
          component: () => import('../pages/Authoring/AuthoringDetail.vue'),
        },
        {
          path: '/infer/detail',
          name: 'InferDetail',
          component: () => import('../pages/Infer/InferDetail.vue'),
        },
        {
          path: '/dynamo/detail',
          name: 'DynamoDetail',
          component: () => import('../pages/Dynamo/DynamoDetail.vue'),
        },
        {
          path: '/infera/detail',
          name: 'InferaDetail',
          component: () => import('../pages/Infera/InferaDetail.vue'),
        },
        {
          path: '/atom/detail',
          name: 'AtomDetail',
          component: () => import('../pages/Atom/AtomDetail.vue'),
        },
        {
          path: '/sglang-router/detail',
          name: 'SGLangRouterDetail',
          component: () => import('../pages/SGLangRouter/SGLangRouterDetail.vue'),
        },
        {
          path: '/workspace',
          name: 'Workspace',
          component: () => import('../pages/Workspace/index.vue'),
          meta: { requiresWorkspaceAdmin: true },
        },
        {
          path: '/workspace/detail',
          name: 'WorkspaceDetail',
          component: () => import('../pages/Workspace/WorkspaceDetail.vue'),
          meta: { requiresWorkspaceAdmin: true },
        },
        {
          path: '/usermanage',
          name: 'UserManage',
          component: () => import('../pages/UserManage/index.vue'),
        },
        {
          path: '/qos',
          name: 'Qos',
          component: () => import('../pages/Qos/index.vue'),
          meta: { requiresSystemAdminWrite: true },
        },
        {
          path: '/qos/create',
          name: 'QosCreate',
          component: () => import('../pages/Qos/QosEdit.vue'),
          meta: { requiresSystemAdminWrite: true },
        },
        {
          path: '/qos/edit',
          name: 'QosEdit',
          component: () => import('../pages/Qos/QosEdit.vue'),
          meta: { requiresSystemAdminWrite: true },
        },
        {
          path: '/qos/detail',
          name: 'QosDetail',
          component: () => import('../pages/Qos/QosDetail.vue'),
          meta: { requiresSystemAdminWrite: true },
        },
        {
          path: '/preflight',
          name: 'Diagnoser',
          component: () => import('../pages/Diagnoser/index.vue'),
          meta: { requiresSystemAdmin: true },
        },
        {
          path: '/preflight/detail',
          name: 'DiagnoserDetail',
          component: () => import('../pages/Diagnoser/PreflightDetail.vue'),
          meta: { requiresWorkspaceAdmin: true },
        },
        {
          path: '/preflight/ws',
          name: 'WorkspacePreflight',
          component: () => import('../pages/Preflight/index.vue'),
        },
        {
          path: '/preflight/ws/detail',
          name: 'WorkspacePreflightDetail',
          component: () => import('../pages/Preflight/PreflightDetail.vue'),
        },
        {
          path: '/download',
          name: 'Download',
          component: () => import('../pages/Download/index.vue'),
        },
        {
          path: '/download/detail',
          name: 'DownloadDetail',
          component: () => import('../pages/Download/DownloadDetail.vue'),
        },
        {
          path: '/fault',
          name: 'Fault',
          component: () => import('../pages/Fault/index.vue'),
          meta: { requiresSystemAdmin: true },
        },
        {
          path: '/alerts',
          component: () => import('../pages/Alerts/index.vue'),
          meta: { menu: '/alerts' },
          children: [
            {
              path: '',
              name: 'Alerts',
              component: () => import('../pages/Alerts/AlertList.vue'),
              meta: { tab: 'Alerts' },
            },
            {
              path: 'silences',
              name: 'AlertSilences',
              component: () => import('../pages/Alerts/AlertSilences.vue'),
              meta: { tab: 'Silences' },
            },
            {
              path: 'rules',
              name: 'AlertRules',
              component: () => import('../pages/Alerts/AlertRules.vue'),
              meta: { tab: 'Rules', requiresSystemAdmin: true },
            },
            {
              path: 'channels',
              name: 'AlertChannels',
              component: () => import('../pages/Alerts/AlertChannels.vue'),
              meta: { tab: 'Channels', requiresSystemAdmin: true },
            },
            {
              path: 'templates',
              name: 'AlertTemplates',
              component: () => import('../pages/Alerts/AlertTemplates.vue'),
              meta: { tab: 'Templates', requiresSystemAdmin: true },
            },
            {
              path: 'deliveries',
              name: 'AlertDeliveries',
              component: () => import('../pages/Alerts/AlertDeliveries.vue'),
              meta: { tab: 'Deliveries', requiresSystemAdmin: true },
            },
          ],
        },
        {
          path: '/alerts/:id',
          name: 'AlertDetail',
          component: () => import('../pages/Alerts/AlertDetail.vue'),
          props: true,
          meta: { menu: '/alerts' },
        },
        {
          path: '/nodeflavor',
          name: 'NodeFlavor',
          component: () => import('../pages/NodeFlavor/index.vue'),
          meta: { requiresSystemAdmin: true },
        },
        {
          path: '/flavors/:id',
          name: 'nodeFlavorDetail',
          component: () => import('../pages/NodeFlavor/FlavorDetail.vue'),
          props: (route) => ({ id: route.params.id }),
          meta: { requiresSystemAdmin: true },
        },
        {
          path: '/secrets',
          name: 'secrets',
          component: () => import('../pages/Secrets/index.vue'),
        },
        {
          path: '/quickstart',
          name: 'QuickStart',
          component: () => import('../pages/QuickStart/index.vue'),
          meta: { requiresSystemAdmin: true },
        },
        {
          path: '/userquickstart',
          name: 'UserQuickStart',
          component: () => import('../pages/QuickStart/UserQuickStart.vue'),
        },
        {
          path: '/images',
          name: 'Images',
          component: () => import('../pages/Images/index.vue'),
        },
        {
          path: '/registries',
          name: 'ImageReg',
          component: () => import('../pages/ImageReg/index.vue'),
          meta: { requiresSystemAdmin: true },
        },
        {
          path: '/webshell',
          name: 'WebShellPage',
          component: () => import('@/pages/WebShell/index.vue'),
        },
        {
          path: '/publickeys',
          name: 'PublicKeys',
          component: () => import('@/pages/PublicKeys/index.vue'),
        },
        {
          path: '/settings',
          name: 'UserSettings',
          component: () => import('@/pages/Settings/index.vue'),
        },
        {
          path: '/addontemplate',
          name: 'AddonTemp',
          component: () => import('@/pages/AddonTemp/index.vue'),
          meta: { requiresSystemAdmin: true },
        },
        {
          path: '/addons',
          name: 'Addons',
          component: () => import('@/pages/Addons/index.vue'),
          meta: { requiresSystemAdmin: true },
        },
        {
          path: '/addon-suites',
          name: 'AddonSuites',
          component: () => import('@/pages/AddonSuites/index.vue'),
          meta: { requiresSystemAdmin: true },
        },
        {
          path: '/addon-suites/detail',
          name: 'AddonSuiteDetail',
          component: () => import('@/pages/AddonSuites/SuiteDetail.vue'),
          meta: { requiresSystemAdmin: true },
        },
        {
          path: '/post-training',
          name: 'PostTraining',
          component: () => import('@/pages/PostTraining/index.vue'),
          children: [
            {
              path: 'create',
              name: 'PostTrainingCreate',
              component: () => import('@/pages/PostTraining/Create/index.vue'),
            },
          ],
        },
        {
          path: '/post-training/detail',
          name: 'PostTrainingDetail',
          component: () => import('@/pages/PostTraining/Detail.vue'),
        },
        {
          path: '/posttrain',
          name: 'PostTrain',
          component: () => import('@/pages/PostTrain/index.vue'),
        },
        {
          path: '/posttrain/detail',
          name: 'PostTrainDetail',
          component: () => import('@/pages/PostTrain/PostTrainDetail.vue'),
        },
        {
          path: '/model-square',
          name: 'ModelSquare',
          component: () => import('@/pages/ModelSquare/index.vue'),
        },
        {
          path: '/model-square/detail/:id',
          name: 'ModelSquareDetail',
          component: () => import('@/pages/ModelSquare/ModelSquareDetail.vue'),
        },
        {
          path: '/deploy',
          name: 'Deploy',
          component: () => import('@/pages/Deploy/index.vue'),
          meta: { requiresSystemAdmin: true },
        },
        {
          path: '/deploy/detail',
          name: 'DeployDetail',
          component: () => import('@/pages/Deploy/DeployDetail.vue'),
          meta: { requiresSystemAdmin: true },
        },
        {
          path: '/dataset',
          name: 'Dataset',
          component: () => import('@/pages/Dataset/index.vue'),
        },
        {
          path: '/evaluation',
          name: 'Evaluation',
          component: () => import('@/pages/Evaluation/index.vue'),
        },
        {
          path: '/evaluation/:taskId',
          name: 'EvaluationDetail',
          component: () => import('@/pages/Evaluation/EvaluationDetail.vue'),
        },
        {
          path: '/model-optimization',
          name: 'ModelOptimization',
          component: () => import('@/pages/ModelOptimization/index.vue'),
        },
        {
          path: '/model-optimization/:id',
          name: 'ModelOptimizationDetail',
          component: () => import('@/pages/ModelOptimization/Detail.vue'),
          props: true,
        },
        {
          path: '/manageapikeys',
          name: 'APIKeys',
          component: () => import('@/pages/APIKeys/index.vue'),
        },
        {
          path: '/auditlogs',
          name: 'AuditLogs',
          component: () => import('@/pages/AuditLogs/index.vue'),
          meta: { requiresSystemAdmin: true },
        },
        {
          path: '/sso-access',
          name: 'SsoAccess',
          component: () => import('@/pages/SsoAccess/index.vue'),
          meta: { requiresSystemAdmin: true },
        },
        {
          path: '/user-group',
          redirect: '/sso-access',
        },
        {
          path: '/tools',
          name: 'Tools',
          component: () => import('@/pages/Tools/index.vue'),
        },
        {
          path: '/workload-manage',
          name: 'WorkloadManage',
          component: () => import('@/pages/WorkloadManage/index.vue'),
          meta: { requiresWorkspaceAdmin: true },
        },
        {
          path: '/litellm-gateway',
          name: 'LLMGateway',
          component: () => import('@/pages/LLMGateway/index.vue'),
        },
        // allowNoAccess: open to signed-in users without any workspace or cluster; see clusterReady.ts.
        {
          path: '/workspace-access',
          name: 'WorkspaceAccess',
          component: () => import('@/pages/WorkspaceAccess/index.vue'),
          meta: { allowNoAccess: true },
        },
        {
          path: '/workspace-access/approvals',
          name: 'WorkspaceAccessApprovals',
          component: () => import('@/pages/WorkspaceAccess/Approvals.vue'),
          meta: { allowNoAccess: true },
        },
        {
          path: '/workspace-access/requests/:id',
          name: 'WorkspaceAccessRequest',
          component: () => import('@/pages/WorkspaceAccess/RequestDetail.vue'),
          meta: { allowNoAccess: true },
        },
        {
          path: '/claw',
          name: 'PrimusClaw',
          component: () => import('@/pages/PocoChatPage/index.vue'),
          meta: { hideInMenu: true },
        },
      ],
    },
    {
      path: '/:pathMatch(.*)*',
      name: 'NotFound',
      component: () => import('@/pages/Error/404Page.vue'),
    },
  ],
})

setupAuthGuard(router)
setupClusterGuard(router)

// ---------------------------------------------------------------------------
// Handle dynamic-import failures (stale chunk after redeployment)
// ---------------------------------------------------------------------------
// When a new version is deployed the old hashed JS chunks are removed.
// If the user's browser still holds references to those old chunks, clicking a
// menu item triggers "Failed to fetch dynamically imported module".
// We catch that error and force a full page reload so the browser fetches the
// latest entry-point and chunk manifest.
// A sessionStorage flag prevents an infinite reload loop if the error persists.
// ---------------------------------------------------------------------------
const RELOAD_FLAG = '__dynamic_import_reload__'

router.onError((error, to) => {
  const isDynamicImportError =
    error.message?.includes('Failed to fetch dynamically imported module') ||
    error.message?.includes('Importing a module script failed') ||
    error.message?.includes('error loading dynamically imported module') ||
    error.name === 'ChunkLoadError'

  if (isDynamicImportError) {
    const reloadKey = `${RELOAD_FLAG}:${to.fullPath}`
    // Only auto-reload once per route to avoid infinite loops
    if (!sessionStorage.getItem(reloadKey)) {
      console.warn(
        `[Router] Dynamic import failed for "${to.fullPath}", reloading page to fetch latest assets…`,
      )
      sessionStorage.setItem(reloadKey, '1')
      window.location.assign(to.fullPath)
    } else {
      // Already reloaded once — clear the flag so a future deploy can retry
      sessionStorage.removeItem(reloadKey)
      console.error(
        `[Router] Dynamic import still failing after reload for "${to.fullPath}". Please hard-refresh (Ctrl+Shift+R).`,
      )
    }
  }
})

export default router
