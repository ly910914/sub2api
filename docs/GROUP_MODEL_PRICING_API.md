# 使用 API Key 查询分组模型单价

`GET /v1/sub2api/billing?include=model_pricing`

在标准模式下，用绑定到目标分组的模型 API Key 即可查询输入、输出、缓存写入和缓存读取单价。接口只列出符合该分组白名单、按 token 计费的模型。查询免费，余额为零或 Key 额度用尽时仍可使用。

## 请求

将示例域名换成服务地址，并将 Key 放入环境变量 `SUB2API_API_KEY`。请求头支持 `Authorization: Bearer <API_KEY>` 或 `x-api-key: <API_KEY>`。

```bash
curl -sS 'https://sub2api.example.com/v1/sub2api/billing?include=model_pricing' \
  -H "Authorization: Bearer $SUB2API_API_KEY"
```

PowerShell 调用示例

```powershell
$baseUrl = 'https://sub2api.example.com'
$billing = Invoke-RestMethod -Uri "$baseUrl/v1/sub2api/billing?include=model_pricing" -Headers @{
    Authorization = "Bearer $env:SUB2API_API_KEY"
}
$billing | ConvertTo-Json -Depth 4
```

省略 `include` 时返回倍率信息。需要同时展示分组名称和说明时，传 `include=group,model_pricing`，可用的 `group_name` 和 `group_description` 会出现在响应根对象中。

## 成功响应

`HTTP 200` 返回 JSON，从根字段 `model_pricing` 读取价格列表。以下示例的分组倍率为 `0.75`。

```json
{
  "object": "sub2api.key_billing",
  "schema_version": 1,
  "billing_scope": "token",
  "group_rate_multiplier": 0.75,
  "resolved_rate_multiplier": 0.75,
  "peak_rate_enabled": false,
  "effective_rate_multiplier": 0.75,
  "observed_at": "2026-12-15T04:00:00Z",
  "model_pricing": [
    {
      "model": "public-model",
      "input_price": 0.000003,
      "output_price": 0.000009,
      "cache_write_price": null,
      "cache_read_price": 0
    }
  ]
}
```

`model_pricing` 按模型的公开名称排序。没有可列出的 token 模型时返回 `[]`。

| 字段 | 含义 |
| --- | --- |
| `model` | 调用时使用的公开模型名 |
| `input_price` | 输入单价 |
| `output_price` | 输出单价 |
| `cache_write_price` | 标准时长的缓存写入单价 |
| `cache_read_price` | 缓存读取单价 |

四项单价的单位均为 **USD/token**。换算成每百万 token 的价格只需乘以 1,000,000。上例中的输入价 `0.000003` 即 **3 美元/百万 token**。`0` 表示该项免费。`null` 表示该项缺价，或价格取决于实际路由或上游响应。

报价取 `observed_at`（UTC）时刻的基础上下文长度档位。四项单价已计入 `effective_rate_multiplier`（生效的用户或分组倍率 × 分组当时的高峰倍率）和适用的模型分时倍率。OpenAI 模型按省略 `service_tier` 时的生效档位报价，含分组强制档位和 Fast 按标准价计费的设置。长上下文、其他缓存时长、请求指定的服务档位或推理强度按实际请求结算。

## 常见错误

| HTTP 状态码 | 含义 |
| --- | --- |
| `400` | Key 放在了 URL 的 `key` 或 `api_key` 参数中，请改用请求头 |
| `401` | 缺少 API Key、Key 无效或已停用，或用户账号已停用 |
| `403` | Key 尚未绑定分组、分组不可用，或当前用户或 IP 无权访问 |
| `404` | 服务运行在简单模式，此接口仅在标准模式提供 |
| `503` | 暂时无法取得模型报价，可稍后重试 |
