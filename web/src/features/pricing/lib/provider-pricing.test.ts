/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { assert, describe, test } from 'vitest'

import { SORT_OPTIONS } from '../constants.ts'
import type { PricingModel, VideoTokenMatrixPricing } from '../types.ts'
import { sortModels } from './filters.ts'
import {
  getLowestVideoTokenMatrixPrice,
  getExpressionVideoTokenMatrixPricing,
  getVideoTokenMatrixPricing,
  scaleVideoTokenPricingTiers,
} from './provider-pricing.ts'

const matrix: VideoTokenMatrixPricing = {
  kind: 'video_token_matrix',
  currency: 'CNY',
  unit: '1M_video_tokens',
  tiers: [
    { resolution: '720p', without_video: 46, with_video: 28 },
    { resolution: '1080p', without_video: 51, with_video: 31 },
  ],
}

function modelWithProviderPricing(
  providerPricing?: VideoTokenMatrixPricing
): PricingModel {
  return {
    id: 1,
    model_name: 'provider-defined-model',
    quota_type: 0,
    model_ratio: 37.5,
    completion_ratio: 1,
    enable_groups: ['default'],
    provider_pricing: providerPricing,
  }
}

describe('provider pricing', () => {
  test('preserves configured zero rates and rejects unsupported formulas without guessing prices', () => {
    const model: PricingModel = {
      ...modelWithProviderPricing(),
      model_name: 'doubao-seedance-2.0-pro',
      billing_mode: 'tiered_expr',
      billing_expr: 'tier("base", u("tokens") * 0 / 7.3 / 1000000)',
      billing_usage_schema: {
        tokens: { type: 'number', unit: 'token' },
        resolution: { enum: ['720p'] },
        video_input: { enum: ['none', 'video'] },
      },
    }
    assert.deepEqual(getExpressionVideoTokenMatrixPricing(model, 7.3)?.tiers, [
      { resolution: '720p', without_video: 0, with_video: 0 },
    ])
    assert.closeTo(
      getExpressionVideoTokenMatrixPricing(
        {
          ...model,
          billing_expr: 'tier("base", u("tokens") * 47.5 / 7.3 / 1000000)',
        },
        7.3
      )?.tiers[0].without_video ?? 0,
      47.5,
      1e-9
    )
    for (const expression of [
      'tier("base", u("tokens") * 46 / 0 / 1000000)',
      'tier("base", u("tokens") * 46 / u("tokens") / 1000000)',
      'tier("base", u("tokens") * 46 / 7.3 / 1000000 + 1)',
      '(tier("base", u("tokens") * 46 / 7.3 / 1000000)) * (param("quality") == "high" ? 2 : 1)',
    ]) {
      assert.isNull(
        getExpressionVideoTokenMatrixPricing(
          { ...model, billing_expr: expression },
          7.3
        )
      )
    }
    assert.isNull(getExpressionVideoTokenMatrixPricing(model, Number.NaN))
    assert.isNull(
      getExpressionVideoTokenMatrixPricing(
        { ...model, model_name: 'unrelated' },
        7.3
      )
    )
    assert.isNull(
      getExpressionVideoTokenMatrixPricing(
        { ...model, billing_usage_schema: undefined },
        7.3
      )
    )
  })

  test('recognizes a video matrix from its contract instead of the model name', () => {
    assert.equal(
      getVideoTokenMatrixPricing(modelWithProviderPricing(matrix)),
      matrix
    )
    assert.equal(getVideoTokenMatrixPricing(modelWithProviderPricing()), null)
  })

  test('rejects malformed provider pricing instead of rendering partial data', () => {
    const malformedModel = {
      ...modelWithProviderPricing(),
      provider_pricing: {
        ...matrix,
        tiers: [{ resolution: '720p', without_video: Number.NaN }],
      },
    } as unknown as PricingModel

    assert.equal(getVideoTokenMatrixPricing(malformedModel), null)
  })

  test('applies the selected group ratio directly to CNY matrix prices', () => {
    assert.deepEqual(scaleVideoTokenPricingTiers(matrix, 1.5), [
      { resolution: '720p', without_video: 69, with_video: 42 },
      { resolution: '1080p', without_video: 76.5, with_video: 46.5 },
    ])
  })

  test('sorts matrix models by their lowest valid base CNY price', () => {
    const providerModel = modelWithProviderPricing(matrix)
    const genericModel = {
      ...modelWithProviderPricing(),
      id: 2,
      model_name: 'generic-model',
      model_ratio: 30,
    }

    assert.equal(getLowestVideoTokenMatrixPrice(matrix), 28)
    assert.deepEqual(
      sortModels([genericModel, providerModel], SORT_OPTIONS.PRICE_LOW).map(
        (model) => model.model_name
      ),
      ['provider-defined-model', 'generic-model']
    )
  })
})
