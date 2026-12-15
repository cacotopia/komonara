import { expect, it } from 'vitest'

import { machinePool } from '@/test/fixtures'

import {
  machinePoolConnectionCheckRequest,
  machinePoolCreateRequest,
  machinePoolFormAfterProviderChange,
  machinePoolFormDefaults,
  machinePoolFormFromPool,
  machinePoolUpdateRequest,
} from './MachinePoolDialogState'
import { machinePoolFormValid } from './machinePoolValidation'

it('creates and edits a CubeSandbox template pool with a self-hosted API URL', () => {
  const values = {
    ...machinePoolFormAfterProviderChange(machinePoolFormDefaults, 'cubesandbox'),
    name: 'cube-pool',
    image: ' tpl-ubuntu ',
    providerScope: 'http://127.0.0.1:3000',
    maxMachines: '3',
    secretId: 'sec_cube',
  }
  expect(machinePoolFormValid(values)).toBe(true)
  expect(machinePoolCreateRequest(values)).toMatchObject({
    provider: 'cubesandbox',
    provider_config: { api_base_url: 'http://127.0.0.1:3000' },
    default_machine_provider_options: { template: 'tpl-ubuntu' },
    default_machine_cpu: 2,
    default_machine_memory_mb: 4096,
    max_total_cpu: 6,
    max_total_memory_mb: 12288,
    max_machine_cpu: 2,
    max_machine_memory_mb: 4096,
  })

  const pool = machinePool({
    provider: 'cubesandbox',
    provider_auth_secret_id: 'sec_cube',
    provider_config: {
      api_base_url: 'http://127.0.0.1:3000',
      envd_scheme: 'http',
      allowed_templates: ['*'],
    },
    default_machine_cpu: 2,
    default_machine_memory_mb: 4096,
    default_machine_provider_options: {
      template: 'tpl-ubuntu',
      startup_script: 'echo ready',
    },
    max_total_cpu: 6,
    max_total_memory_mb: 12288,
    max_machine_cpu: 2,
    max_machine_memory_mb: 4096,
  })
  const form = machinePoolFormFromPool(pool)
  if (!form) throw new Error('Expected CubeSandbox pool form')
  expect(form).toMatchObject({
    providerScope: 'http://127.0.0.1:3000',
    image: 'tpl-ubuntu',
    cpu: '2',
    memoryGb: '4',
  })

  const moved = { ...form, providerScope: 'https://cube-api.example.com', image: 'tpl-debian' }
  const update = machinePoolUpdateRequest(pool, moved)
  expect(update.provider_config).toEqual({
    api_base_url: 'https://cube-api.example.com',
    // Advanced keys are not editable in the dialog and must survive an update.
    envd_scheme: 'http',
    allowed_templates: ['*'],
  })
  expect(update.default_machine_provider_options).toEqual({
    template: 'tpl-debian',
    startup_script: 'echo ready',
  })

  expect(machinePoolConnectionCheckRequest(form, pool.provider_config)).toMatchObject({
    provider: 'cubesandbox',
    provider_auth_secret_id: 'sec_cube',
    provider_config: pool.provider_config,
  })
})

it('requires the Cube API URL and a template', () => {
  const values = {
    ...machinePoolFormAfterProviderChange(machinePoolFormDefaults, 'cubesandbox'),
    name: 'cube-pool',
    maxMachines: '3',
    secretId: 'sec_cube',
  }
  expect(machinePoolFormValid(values)).toBe(false)

  expect(machinePoolFormValid({ ...values, providerScope: 'http://127.0.0.1:3000' })).toBe(false)

  expect(
    machinePoolFormValid({
      ...values,
      providerScope: 'http://127.0.0.1:3000',
      image: 'tpl-ubuntu',
    }),
  ).toBe(true)
})
