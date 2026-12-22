package model

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
)

func TestWalletQuotaReminder(t *testing.T) {
	for _, mode := range []string{"local", "redis"} {
		t.Run(mode, func(t *testing.T) {
			resetBatchUpdateTestState(t)
			previous := common.QuotaRemindThreshold
			common.QuotaRemindThreshold = 50
			t.Cleanup(func() { common.QuotaRemindThreshold = previous })
			user := createReserveTestUser(t, 100)
			t.Cleanup(func() {
				quotaReminderMarks.Delete(user.Id)
				require.NoError(t, DB.Unscoped().Delete(&user).Error)
			})
			if mode == "redis" {
				useUserCacheMiniRedis(t)
				require.NoError(t, populateUserCache(user))
			}
			common.BatchUpdateEnabled = true
			require.NoError(t, DecreaseUserQuota(user.Id, 70, false))
			require.Equal(t, 100, getUserQuotaFromDB(t, user.Id))
			balance, err := GetSettledUserQuota(user.Id)
			require.NoError(t, err)
			require.Equal(t, 30, balance)

			var winners atomic.Int32
			var wg sync.WaitGroup
			for range 16 {
				wg.Go(func() {
					claimed, err := ClaimWalletQuotaReminder(user.Id, true)
					if err != nil {
						t.Error(err)
					} else if claimed {
						winners.Add(1)
					}
				})
			}
			wg.Wait()
			require.EqualValues(t, 1, winners.Load())

			// Two credits take the settled balance to 49 and then exactly 50.
			// Only reaching the threshold re-arms the next low-balance alert.
			for _, credit := range []int{19, 1} {
				_, err := AdjustUserQuota(user.Id, common.RoleRootUser, "add", credit)
				require.NoError(t, err)
				if credit == 1 {
					require.NoError(t, DecreaseUserQuota(user.Id, 1, false))
				}
				balance, err := GetSettledUserQuota(user.Id)
				require.NoError(t, err)
				require.Equal(t, 49, balance)
				claimed, err := ClaimWalletQuotaReminder(user.Id, balance < 50)
				require.NoError(t, err)
				require.Equal(t, credit == 1, claimed)
			}
		})
	}
}
