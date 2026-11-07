package review

import "cc-team-go/internal/config"

// FromCodeReviewConfig adapts the admin-side config.CodeReviewConfig into the
// review runtime configuration. It exists so internal/review never imports the
// config package at runtime construction time (no init cycle), while the
// worker command can still be wired from the shared config file.
func FromCodeReviewConfig(c config.CodeReviewConfig, serverPort int) Config {
	cfg := Config{
		Enabled:                  c.Enabled,
		OCRPath:                  c.OCRPath,
		OCRConfigMode:            c.OCRConfigMode,
		WorkspaceDir:             c.WorkspaceDir,
		PerRepoDiskLimitMB:       c.PerRepoDiskLimitMB,
		MaxParallelJobs:          c.MaxParallelJobs,
		DefaultTimeoutMinutes:    c.DefaultTimeoutMinutes,
		DefaultConcurrency:       c.DefaultConcurrency,
		DefaultEffort:            c.DefaultEffort,
		DefaultMaxTokensBudget:   c.DefaultMaxTokensBudget,
		AutoResumeRounds:         c.AutoResumeRounds,
		LLMRequestTimeoutSeconds: c.LLMRequestTimeoutSeconds,
		ColdStartCommits:         c.ColdStartCommits,
		DailyTokenBudget:         c.DailyTokenBudget,
		RunRetentionDays:         c.RunRetentionDays,
		KeepRunsPerRepo:          c.KeepRunsPerRepo,
		StoreComments:            boolPtr(c.StoreComments),
		NotifyOn:                 c.NotifyOn,
		WebhookSecret:            c.WebhookSecret,
		WebhookDebounceSeconds:   c.WebhookDebounceSeconds,
		NotifyCommitAuthor:       boolPtr(c.NotifyCommitAuthor),
		NotifyMembers:            boolPtr(c.NotifyMembers),
		ProviderKey:              c.ProviderKey,
		ProviderProfile:          c.ProviderProfile,
		ProviderName:             c.ProviderName,
		ProviderURL:              c.ProviderURL,
		ProviderProtocol:         c.ProviderProtocol,
		ProviderModel:            c.ProviderModel,
		Background:               c.Background,
		Language:                 c.Language,
		Exclude:                  append([]string(nil), c.Exclude...),
		APIKeys:                  append([]string(nil), c.APIKeys...),
	}
	for _, r := range c.Repos {
		if r == nil {
			continue
		}
		rp := Repo{
			ID:          r.ID,
			Name:        r.Name,
			Source:      r.Source,
			URL:         r.URL,
			LocalPath:   r.LocalPath,
			Branch:      r.Branch,
			AuthType:    r.AuthType,
			Credential:  r.Credential,
			Username:    r.Username,
			Members:     append([]string(nil), r.Members...),
			Enabled:     boolPtr(r.Enabled),
			APITrigger:  r.APITrigger,
			PushTrigger: r.PushTrigger,
			CreatedAt:   r.CreatedAt,
			UpdatedAt:   r.UpdatedAt,
			Schedule: Schedule{
				Mode:          r.Schedule.Mode,
				IntervalHours: r.Schedule.IntervalHours,
				At:            r.Schedule.At,
				Weekdays:      append([]int(nil), r.Schedule.Weekdays...),
			},
			Overrides: Overrides{Exclude: append([]string(nil), r.Overrides.Exclude...)},
		}
		if r.Overrides.Background != nil {
			rp.Overrides.Background = *r.Overrides.Background
		}
		if r.Overrides.TimeoutMinutes != nil {
			rp.Overrides.TimeoutMinutes = *r.Overrides.TimeoutMinutes
		}
		if r.Overrides.ColdStartCommits != nil {
			rp.Overrides.ColdStartCommits = *r.Overrides.ColdStartCommits
		}
		cfg.Repos = append(cfg.Repos, rp)
	}
	return NormalizeConfig(cfg, serverPort)
}
