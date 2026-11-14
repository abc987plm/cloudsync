# -*- coding: utf-8 -*-
"""openapi 1.3.0 补：搜索阈值回显 / PARAM_FAMILY_RO / ConfirmChallenge 补 confirmWord+reason"""
p = 'docs/openapi.yaml'
s = open(p, encoding='utf-8').read()
n0 = len(s)

def rep(old, new, cnt=1):
    global s
    assert s.count(old) == cnt, (s.count(old), old[:60])
    s = s.replace(old, new)

# 1) 搜索响应回显阈值（UAT-34 断言「接口与 UI 均可查阈值」）
rep('''                          truncated:
                            type: boolean
                            description: 命中数 > 5000 时为 true（阈值常量 `searchMaxResults = 5000`）''',
    '''                          truncated:
                            type: boolean
                            description: 命中数 > 5000 时为 true（`LIMIT 5001` 探测，取 5000 返回）
                          maxResults:
                            type: integer
                            description: |
                              截断阈值**回显**，恒为 5000（常量 `searchMaxResults`）。
                              【评审 P2-03 整改 2026-11-14】SRS UAT-34 要求「接口与 UI 均可查阈值」，
                              故由服务端回显而非前端硬编码；阈值变更时本字段随之变化，UAT 据此断言。''')

# 2) /sync-roots POST 400：补 PARAM_FAMILY_RO
rep('''            `PARAM_CLOUD_NESTED`（【评审 P1-12 整改】同账号云端路径为已有同步盘云端路径的
            父或子 → 拒绝；跨账号云端嵌套**允许**）''',
    '''            `PARAM_CLOUD_NESTED`（【评审 P1-12 整改】同账号云端路径为已有同步盘云端路径的
            父或子 → 拒绝；跨账号云端嵌套**允许**）/
            `PARAM_FAMILY_RO`（【评审 P0-02 整改 2026-11-14】目标空间是**家庭云**（只读）：
            仅允许 `direction=down_only`。选 `bidir`/`up_only` 时**必须在保存前拒绝**，
            不得静默降级为 `down_only`——SRS FR-1C 明确要求「给明确提示」）''')

# 3) /sync-roots PATCH 400：写出具体码（原来只 $ref BadRequest）
rep('''                      data: { $ref: "#/components/schemas/SyncRoot" }
        "400": { $ref: "#/components/responses/BadRequest" }
    delete:
      tags: [sync]
      summary: 解绑同步盘''',
    '''                      data: { $ref: "#/components/schemas/SyncRoot" }
        "400":
          description: |
            与创建同源：`PARAM_LOCAL_NESTED` / `PARAM_CLOUD_NESTED` / `PARAM_FAMILY_RO` /
            `PARAM_CASE_COLLISION` / `PARAM_OUT_OF_RANGE`。
            **`PARAM_FAMILY_RO`（【评审 P0-02 整改】）**：家庭云同步盘只允许 `down_only`，
            把 `direction` 改成 `bidir`/`up_only` 时必须 400 拒绝，**不得静默降级**。
          content:
            application/json:
              schema: { $ref: "#/components/schemas/Envelope" }
    delete:
      tags: [sync]
      summary: 解绑同步盘''')

# 4) /sync-roots/{syncRootId}/direction：补 400 PARAM_FAMILY_RO，并修正 impact 字段名
rep('''        危险操作（【评审 P0-04 整改】）：未携带 `confirmToken` 时返回 **403 `SYS_CONFIRM_REQUIRED`**，''',
    '''        危险操作（【评审 P0-04 整改】）。**家庭云同步盘（只读空间）本端点直接 400 `PARAM_FAMILY_RO`**，
        不进入确认流——只读空间的可用方向只有 `down_only`，切换到其他方向在语义上不成立
        （【评审 P0-02 整改 2026-11-14】）。
        未携带 `confirmToken` 时返回 **403 `SYS_CONFIRM_REQUIRED`**，''')
rep('''        "403":
          description: |
            `SYS_CONFIRM_REQUIRED`：需先确认影响面。`data` = `ConfirmChallenge`
            `{confirmToken, expiresAt, impact:{files,bytes,sample[]}}`''',
    '''        "400":
          description: |
            `PARAM_FAMILY_RO`（家庭云同步盘只读，不允许切到 `bidir`/`up_only`）/
            `PARAM_INVALID`（`localOnlyStrategy` 缺失或非法）
          content:
            application/json:
              schema: { $ref: "#/components/schemas/Envelope" }
        "403":
          description: |
            `SYS_CONFIRM_REQUIRED`：需先确认影响面。`data` = `ConfirmChallenge`
            `{confirmToken, expiresAt, impact:{files,bytes,sample[]}, confirmWord?, reason}`''')

# 5) SyncRootCreate.direction 说明家庭云约束
rep('''        direction: { type: string, enum: [bidir, up_only, down_only], default: bidir }''',
    '''        direction:
          type: string
          enum: [bidir, up_only, down_only]
          default: bidir
          description: |
            同步方向。**【评审 P0-02 整改 2026-11-14】家庭云（只读空间）只允许 `down_only`**：
            传 `bidir`/`up_only` 返回 400 `PARAM_FAMILY_RO`，**不做静默降级**
            （依据 SRS FR-1C「创建时选双向/仅上传必须在保存前拒绝并给明确提示」）。''')

# 6) Envelope.code 清单补 PARAM_FAMILY_RO
rep('''              `PARAM_MOVE_INTO_SELF` **`PARAM_OUT_OF_RANGE`（1.3.0 补登记）**''',
    '''              `PARAM_MOVE_INTO_SELF` **`PARAM_OUT_OF_RANGE`（1.3.0 补登记）**
              **`PARAM_FAMILY_RO`（1.3.0 新增：家庭云只读空间方向非法）**''')

# 7) ConfirmChallenge 补 confirmWord / reason（SRS FR-24 承载）
rep('''        expiresAt: { type: integer, format: int64, description: 过期时刻（Unix 毫秒） }
        impact: { $ref: "#/components/schemas/ConfirmImpact" }''',
    '''        expiresAt: { type: integer, format: int64, description: 过期时刻（Unix 毫秒） }
        impact: { $ref: "#/components/schemas/ConfirmImpact" }
        confirmWord:
          type: string
          nullable: true
          description: |
            需用户**手工输入**的确认词（SRS FR-24）。仅 `mode=permanent` 删除与
            `mode=purgeCache` 解绑时下发；为空表示本操作无需手输。
            前端**禁止自造确认词文案**，必须原样展示本字段。
        reason:
          type: string
          description: |
            一句话人类可读说明，直接用作确认框副标题（含「只删本地内容，云端不受影响」
            这类风险边界说明），避免前端按端点 switch 拼文案。''')

# 8) changelog 追加本轮三项
rep('''      **FR-31 落地**：创建/修改同步盘增加 `PARAM_CLOUD_NESTED`（同账号云端路径父子嵌套拦截）。''',
    '''      **FR-31 落地**：创建/修改同步盘增加 `PARAM_CLOUD_NESTED`（同账号云端路径父子嵌套拦截）。
      **FR-1C 落地（【评审 P0-02 整改 2026-11-14】）**：增加 `PARAM_FAMILY_RO`——家庭云为只读空间，
      仅允许 `direction=down_only`，创建/改方向时必须 400 拒绝而非静默降级。
      **FR-28 回显（【评审 P2-03 整改 2026-11-14】）**：`/files/search` 响应增加 `maxResults`（=5000）
      阈值回显字段，供 UAT-34 断言「接口与 UI 均可查阈值」。
      **FR-24 承载（【评审 P0-04 整改 2026-11-14】）**：`ConfirmChallenge` 增加 `confirmWord` / `reason`。''')

open(p, 'w', encoding='utf-8', newline='\n').write(s)
print('openapi patched', n0, '->', len(s))
