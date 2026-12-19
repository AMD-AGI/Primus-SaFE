import { describe, expect, it } from 'vitest'
import { readFileSync } from 'node:fs'

const read = (rel: string) => readFileSync(new URL(rel, import.meta.url), 'utf-8')

// Every form that creates a workload offers the switch for the workspace the workload goes to,
// sends it with the form, and fills it back on Clone/Resume from the workload detail.
// The second column is the value a new workload starts with.
const forms: Array<[string, boolean]> = [
  ['../../pages/Training/Components/AddDialog.vue', false],
  ['../../pages/TorchFT/Components/AddDialog.vue', false],
  ['../../pages/Monarch/Components/AddDialog.vue', false],
  ['../../pages/RayJob/Components/AddDialog.vue', false],
  ['../../pages/Infer/Components/AddDialog.vue', false],
  ['../../pages/Authoring/Components/AddDialog.vue', false],
  ['../../pages/CICD/Components/AddDialog.vue', true],
]

describe('Docker in Pod field wiring', () => {
  for (const [file, startsOn] of forms) {
    describe(file, () => {
      const src = read(file)

      it('renders the switch for the target workspace', () => {
        expect(src).toContain(
          startsOn
            ? '<DockerInPodField v-model="form.dockerInPod" :workspace-id="targetWorkspaceId" cicd />'
            : '<DockerInPodField v-model="form.dockerInPod" :workspace-id="targetWorkspaceId" />',
        )
      })

      it('starts with the default of the page and keeps the value on Clone/Resume', () => {
        expect(src).toContain(`  dockerInPod: ${startsOn},`)
        expect(src).toContain(
          startsOn
            ? 'form.dockerInPod = dockerInPodOf(res, true)'
            : 'form.dockerInPod = dockerInPodOf(res)',
        )
      })
    })
  }

  it('keeps the value when a workload is resumed from its detail page', () => {
    expect(read('../../composables/useWorkloadDetail.ts')).toContain(
      'payload.dockerInPod = dockerInPodOf(detail)',
    )
  })
})
