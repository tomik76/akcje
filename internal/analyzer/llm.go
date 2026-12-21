url := fmt.Sprintf(endpointFmt, c.model)
	respBytes, err := c.postWithRetry(ctx, url, body)
	if err != nil {
		return nil, err
	}
